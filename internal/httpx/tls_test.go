package httpx

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// mTLS end to end: server requires a cert from the test CA, client with one is
// identified by CN, client without one is refused.
func TestMTLS(t *testing.T) {
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	write := func(name, typ string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ca := write("ca.pem", "CERTIFICATE", caDER)
	issue := func(cn string, n int64) (string, string) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tpl := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: cn}, NotAfter: time.Now().Add(time.Hour),
			IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		der, _ := x509.CreateCertificate(rand.Reader, tpl, caCert, &k.PublicKey, caKey)
		kb, _ := x509.MarshalECPrivateKey(k)
		return write(cn+".pem", "CERTIFICATE", der), write(cn+"-key.pem", "EC PRIVATE KEY", kb)
	}
	srvCert, srvKey := issue("authz", 2)
	cliCert, cliKey := issue("bff", 3)

	t.Setenv("TLS_CERT_FILE", srvCert)
	t.Setenv("TLS_KEY_FILE", srvKey)
	t.Setenv("TLS_CLIENT_CA_FILE", ca)
	cfg, err := ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{TLSConfig: cfg, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, PeerService(r)) })}
	go srv.ServeTLS(ln, "", "")
	defer srv.Close()
	url := "https://" + ln.Addr().String() + "/"

	t.Setenv("TLS_CA_FILE", ca)
	t.Setenv("TLS_CLIENT_CERT_FILE", cliCert)
	t.Setenv("TLS_CLIENT_KEY_FILE", cliKey)
	tr, err := Transport()
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&http.Client{Transport: tr}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "bff" {
		t.Fatalf("peer = %q", body)
	}

	t.Setenv("TLS_CLIENT_CERT_FILE", "")
	tr, _ = Transport()
	if _, err := (&http.Client{Transport: tr}).Get(url); err == nil {
		t.Fatal("client without cert accepted")
	}

	t.Setenv("TLS_CLIENT_AUTH", "optional")
	if cfg, _ = ServerTLS(); cfg.ClientAuth != tls.VerifyClientCertIfGiven {
		t.Fatalf("optional client auth = %v", cfg.ClientAuth)
	}
}

func TestGetenvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	os.WriteFile(p, []byte("secret\n"), 0o600)
	t.Setenv("X_TEST_SECRET_FILE", p)
	if Getenv("X_TEST_SECRET") != "secret" {
		t.Fatal("file fallback")
	}
	t.Setenv("X_TEST_SECRET", "env")
	if Getenv("X_TEST_SECRET") != "env" {
		t.Fatal("env wins")
	}
}
