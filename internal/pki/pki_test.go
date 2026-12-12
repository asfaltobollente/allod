package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPKIManagerLifecycle(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "allod-pki-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr := NewManager(tmpDir)

	// 1. Ensure Root CA
	if err := mgr.EnsureRootCA(); err != nil {
		t.Fatalf("EnsureRootCA failed: %v", err)
	}

	caCertFile := filepath.Join(tmpDir, "allod-root-ca.crt")
	if _, err := os.Stat(caCertFile); err != nil {
		t.Fatalf("Root CA cert file was not created: %v", err)
	}

	rootPEM, err := mgr.GetRootCACertPEM()
	if err != nil {
		t.Fatalf("GetRootCACertPEM failed: %v", err)
	}
	if !strings.Contains(string(rootPEM), "BEGIN CERTIFICATE") {
		t.Fatalf("Root CA PEM invalid: %s", string(rootPEM))
	}

	// 2. Fingerprint SHA256
	fp, err := mgr.GetRootCAFingerprintSHA256()
	if err != nil {
		t.Fatalf("GetRootCAFingerprintSHA256 failed: %v", err)
	}
	if len(fp) < 32 || !strings.Contains(fp, ":") {
		t.Fatalf("invalid fingerprint: %s", fp)
	}

	// 3. Ensure Server Cert
	if err := mgr.EnsureServerCert(); err != nil {
		t.Fatalf("EnsureServerCert failed: %v", err)
	}

	srvCertPath, srvKeyPath := mgr.GetServerCertPaths()
	srvPEM, err := os.ReadFile(srvCertPath)
	if err != nil {
		t.Fatalf("failed to read server cert: %v", err)
	}
	block, rest := pem.Decode(srvPEM)
	if block == nil {
		t.Fatalf("failed to decode server cert pem")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("failed to parse server cert: %v", err)
	}

	// Verify fullchain in server.crt
	block2, _ := pem.Decode(rest)
	if block2 == nil {
		t.Fatalf("expected server.crt to contain full chain (2 PEM blocks), but only 1 found")
	}
	if len(cert.AuthorityKeyId) == 0 {
		t.Fatalf("expected server cert to have AuthorityKeyId per RFC 5280")
	}

	// Verify fullchain.pem exists
	fullchainPath := filepath.Join(tmpDir, "fullchain.pem")
	if _, err := os.Stat(fullchainPath); err != nil {
		t.Fatalf("fullchain.pem was not created: %v", err)
	}

	// Verify signed by Root CA
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)
	opts := x509.VerifyOptions{
		Roots: roots,
	}
	if _, err := cert.Verify(opts); err != nil {
		t.Fatalf("Server certificate verification against Root CA failed: %v", err)
	}

	// 4. Apple mobileconfig
	mobileconfig, err := mgr.GenerateAppleMobileConfig()
	if err != nil {
		t.Fatalf("GenerateAppleMobileConfig failed: %v", err)
	}
	mcStr := string(mobileconfig)
	if !strings.Contains(mcStr, "<plist version=\"1.0\">") || !strings.Contains(mcStr, "Allod Sovereign Family Root CA") {
		t.Fatalf("Apple mobileconfig missing required fields: %s", mcStr)
	}

	// 5. Status
	status := mgr.GetStatus()
	if status["ca_common_name"] != "Allod Sovereign Family Root CA" {
		t.Fatalf("status ca_common_name mismatch: %v", status)
	}
	if status["days_remaining"].(int) < 80 {
		t.Fatalf("unexpected days_remaining: %v", status["days_remaining"])
	}

	// 6. TLS config check
	tlsCfg := mgr.GetTLSConfig()
	if tlsCfg == nil || tlsCfg.GetCertificate == nil {
		t.Fatalf("invalid tls config")
	}
	tlsCert, err := tlsCfg.GetCertificate(nil)
	if err != nil || tlsCert == nil {
		t.Fatalf("GetCertificate failed: %v", err)
	}
	_ = srvKeyPath
}

func TestNewRootCAHasNoPathLen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pki-existing")
	// Pre-create with overly permissive 0755 to ensure EnsureRootCA tightens to 0700.
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0755)

	mgr := NewManager(dir)
	if err := mgr.EnsureRootCA(); err != nil {
		t.Fatalf("EnsureRootCA failed: %v", err)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0700 {
			t.Errorf("expected PKI storage dir mode 0700, got %04o", fi.Mode().Perm())
		}
	}

	if mgr.rootCert == nil {
		t.Fatalf("expected rootCert to be populated")
	}
	if !mgr.rootCert.IsCA || !mgr.rootCert.BasicConstraintsValid {
		t.Fatalf("expected valid CA basic constraints")
	}
	if mgr.rootCert.MaxPathLen != 0 || !mgr.rootCert.MaxPathLenZero {
		t.Fatalf("expected MaxPathLen=0 and MaxPathLenZero=true, got MaxPathLen=%d, MaxPathLenZero=%v", mgr.rootCert.MaxPathLen, mgr.rootCert.MaxPathLenZero)
	}

	// Verify an intermediate CA signed by this Root CA is rejected during path validation.
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "Allod Unauthorized Sub-CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, mgr.rootCert, &interKey.PublicKey, mgr.rootKey)
	if err != nil {
		t.Fatal(err)
	}
	interCert, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "evil.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"evil.example.com"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, interCert, &leafKey.PublicKey, interKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(mgr.rootCert)
	interPool := x509.NewCertPool()
	interPool.AddCert(interCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: interPool,
	}); err == nil {
		t.Fatalf("expected chain through intermediate CA to fail due to pathlen=0 constraint")
	}

	// Verify re-opening existing CA still tightens directory permissions to 0700.
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0755)
		mgrReload := NewManager(dir)
		if err := mgrReload.EnsureRootCA(); err != nil {
			t.Fatalf("reload EnsureRootCA failed: %v", err)
		}
		if fi, err := os.Stat(dir); err == nil && fi.Mode().Perm() != 0700 {
			t.Errorf("expected existing PKI storage dir tightened to 0700 on reload, got %04o", fi.Mode().Perm())
		}
	}

	// Verify ALLOD_PKI_NAME_CONSTRAINTS=1 adds name constraints on newly generated CA.
	t.Setenv("ALLOD_PKI_NAME_CONSTRAINTS", "1")
	ncDir := filepath.Join(t.TempDir(), "pki-nc")
	ncMgr := NewManager(ncDir)
	if err := ncMgr.EnsureRootCA(); err != nil {
		t.Fatalf("EnsureRootCA with name constraints failed: %v", err)
	}
	if !ncMgr.rootCert.PermittedDNSDomainsCritical || len(ncMgr.rootCert.PermittedDNSDomains) == 0 || len(ncMgr.rootCert.PermittedIPRanges) == 0 {
		t.Errorf("expected PermittedDNSDomains and PermittedIPRanges when ALLOD_PKI_NAME_CONSTRAINTS=1")
	}
}
