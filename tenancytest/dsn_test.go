package tenancytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRewriteDSNPreservesLibpqTLSParams(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca cert.pem")
	writeSelfSignedCA(t, caPath)

	dsn := fmt.Sprintf("host=db.example.com port=5432 user=app password=secret dbname=mydb sslmode=require sslrootcert='%s'", caPath)
	got := withDatabase(dsn, "otherdb")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", got, err)
	}
	if u.Path != "/otherdb" {
		t.Fatalf("path = %q, want /otherdb", u.Path)
	}
	q := u.Query()
	if q.Get("sslmode") != "require" {
		t.Fatalf("sslmode = %q, want require", q.Get("sslmode"))
	}
	if q.Get("sslrootcert") != caPath {
		t.Fatalf("sslrootcert = %q, want %q", q.Get("sslrootcert"), caPath)
	}
}

func writeSelfSignedCA(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tenancytest-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write CA cert: %v", err)
	}
}
