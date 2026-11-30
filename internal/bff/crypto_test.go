package bff

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestSealer(t *testing.T) {
	k1 := "v1:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	k2 := "v2:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))
	old, err := NewSealer(k1)
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := old.Seal([]byte(`{"access_token":"x"}`), "sid-1")
	if !strings.HasPrefix(blob, "v1:") || strings.Contains(blob, "access_token") {
		t.Fatalf("blob %q", blob)
	}
	// rotation: v2 active, v1 still opens
	rot, _ := NewSealer(k1 + "," + k2)
	if rot.active != "v2" {
		t.Fatal("last key must be active")
	}
	if pt, err := rot.Open(blob, "sid-1"); err != nil || string(pt) != `{"access_token":"x"}` {
		t.Fatalf("open old: %q %v", pt, err)
	}
	// wrong session id (AAD), tampered blob, dropped key → all fail
	if _, err := rot.Open(blob, "sid-2"); err == nil {
		t.Fatal("aad not enforced")
	}
	if _, err := rot.Open(blob[:len(blob)-2]+"AA", "sid-1"); err == nil {
		t.Fatal("tamper not detected")
	}
	only2, _ := NewSealer(k2)
	if _, err := only2.Open(blob, "sid-1"); err == nil {
		t.Fatal("dropped key still opens")
	}
	for _, bad := range []string{"", "v1:short", "nocolon", "v1:" + base64.StdEncoding.EncodeToString([]byte("16bytes-16bytes-"))} {
		if _, err := NewSealer(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if sessKey("a") == sessKey("b") || strings.Contains(sessKey("cookie-value"), "cookie") {
		t.Fatal("sessKey must hash")
	}
}
