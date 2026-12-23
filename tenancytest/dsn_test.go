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

func TestRewriteDSNRoundTripSpecialCharsAndIPv6(t *testing.T) {
	cases := []struct {
		name     string
		dsn      string
		wantHost string
		wantUser string
		wantPass string
		wantDB   string
	}{
		{
			name:     "special chars in credentials",
			dsn:      "postgres://user%2B1:p%23ss%2B%25%40word@127.0.0.1:5432/orig?sslmode=disable",
			wantHost: "127.0.0.1",
			wantUser: "user+1",
			wantPass: "p#ss+%@word",
			wantDB:   "nextdb",
		},
		{
			name:     "ipv6 URL",
			dsn:      "postgres://app:secret@[::1]:5433/orig?sslmode=disable",
			wantHost: "::1",
			wantUser: "app",
			wantPass: "secret",
			wantDB:   "nextdb",
		},
		{
			name:     "ipv6 keyword DSN",
			dsn:      "host=::1 port=5434 user=app password='p#1 +2' dbname=orig sslmode=disable",
			wantHost: "::1",
			wantUser: "app",
			wantPass: "p#1 +2",
			wantDB:   "nextdb",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := withDatabase(tc.dsn, tc.wantDB)
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", got, err)
			}
			if u.Hostname() != tc.wantHost {
				t.Fatalf("host = %q, want %q", u.Hostname(), tc.wantHost)
			}
			if u.Path != "/"+tc.wantDB {
				t.Fatalf("db path = %q, want /%s", u.Path, tc.wantDB)
			}
			if u.User.Username() != tc.wantUser {
				t.Fatalf("user = %q, want %q", u.User.Username(), tc.wantUser)
			}
			pass, _ := u.User.Password()
			if pass != tc.wantPass {
				t.Fatalf("password = %q, want %q", pass, tc.wantPass)
			}
		})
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
