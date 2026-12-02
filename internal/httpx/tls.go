package httpx

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Transport security between services (P14). Everything is env-driven and
// unset means plain HTTP, so local compose keeps working:
//
//	TLS_CERT_FILE / TLS_KEY_FILE       serve TLS with this cert (re-read when the file changes)
//	TLS_CLIENT_CA_FILE                 require client certs signed by this CA (mTLS);
//	                                   TLS_CLIENT_AUTH=optional verifies only when one is presented
//	                                   (bff: browsers and the ingress have none)
//	TLS_CA_FILE                        extra trusted root for outbound calls (the internal CA)
//	TLS_CLIENT_CERT_FILE / _KEY_FILE   present this cert to other services
//
// Certificates are issued per service with CN = service name; PeerService
// turns that into the caller identity.

// Getenv reads K, or the file named by K_FILE (mounted secrets: Kubernetes /
// Docker secrets, Vault agent, a KMS-unwrapped file). ponytail: no KMS client
// in-process — the deploy unwraps the data key and mounts the plaintext;
// the service only ever sees env or a file (docs/07-operations §3.3).
func Getenv(k string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	if f := os.Getenv(k + "_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// certLoader reloads a key pair when the cert file's mtime changes
// (cert-manager / SPIRE rotate in place), checking at most every 10s.
type certLoader struct {
	cert, key string
	mu        sync.Mutex
	c         *tls.Certificate
	mod, seen time.Time
}

func (l *certLoader) get() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c != nil && time.Since(l.seen) < 10*time.Second {
		return l.c, nil
	}
	l.seen = time.Now()
	st, err := os.Stat(l.cert)
	if err == nil && (l.c == nil || !st.ModTime().Equal(l.mod)) {
		if c, e := tls.LoadX509KeyPair(l.cert, l.key); e == nil {
			l.c, l.mod = &c, st.ModTime()
		} else {
			err = e
		}
	}
	if l.c == nil {
		return nil, err
	}
	return l.c, nil // keep serving the last good cert on a transient error
}

func pool(file string, withSystem bool) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var p *x509.CertPool
	if withSystem {
		p, _ = x509.SystemCertPool()
	}
	if p == nil {
		p = x509.NewCertPool()
	}
	if !p.AppendCertsFromPEM(pemBytes) {
		return nil, errors.New(file + ": no certificates")
	}
	return p, nil
}

// ServerTLS builds the listener config from env; nil when TLS_CERT_FILE is unset.
func ServerTLS() (*tls.Config, error) {
	cert := os.Getenv("TLS_CERT_FILE")
	if cert == "" {
		return nil, nil
	}
	l := &certLoader{cert: cert, key: os.Getenv("TLS_KEY_FILE")}
	if _, err := l.get(); err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return l.get() }}
	if ca := os.Getenv("TLS_CLIENT_CA_FILE"); ca != "" {
		p, err := pool(ca, false) // only the internal CA may vouch for a service
		if err != nil {
			return nil, err
		}
		cfg.ClientCAs, cfg.ClientAuth = p, tls.RequireAndVerifyClientCert
		if os.Getenv("TLS_CLIENT_AUTH") == "optional" {
			cfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	return cfg, nil
}

// ListenAndServe serves TLS when configured, plain HTTP otherwise.
func ListenAndServe(srv *http.Server) error {
	cfg, err := ServerTLS()
	if err != nil {
		return err
	}
	if cfg == nil {
		return srv.ListenAndServe()
	}
	srv.TLSConfig = cfg
	return srv.ListenAndServeTLS("", "")
}

// Transport is http.DefaultTransport plus the internal CA and our client
// cert (both optional). Services assign it to http.DefaultTransport first
// thing in main so every client — OIDC discovery, OTLP, gateway/authz calls —
// gets it without plumbing.
func Transport() (*http.Transport, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca := os.Getenv("TLS_CA_FILE"); ca != "" {
		p, err := pool(ca, true)
		if err != nil {
			return nil, err
		}
		tc.RootCAs = p
	}
	if cert := os.Getenv("TLS_CLIENT_CERT_FILE"); cert != "" {
		l := &certLoader{cert: cert, key: os.Getenv("TLS_CLIENT_KEY_FILE")}
		if _, err := l.get(); err != nil {
			return nil, err
		}
		tc.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return l.get() }
	}
	t.TLSClientConfig = tc
	return t, nil
}

// PeerService is the CN of the caller's verified client certificate, "" when
// the caller presented none (plain HTTP, browsers, the ingress).
func PeerService(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return ""
	}
	return r.TLS.VerifiedChains[0][0].Subject.CommonName
}
