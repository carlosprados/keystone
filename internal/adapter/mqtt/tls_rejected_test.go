package mqtt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a leaf signed by ca, as PEM certificate and key.
func (ca testCA) issue(t *testing.T, name string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k})
}

// mtlsBroker accepts TLS connections that must present a client certificate
// issued by clientCA, and drops every connection after the handshake.
func mtlsBroker(t *testing.T, serverCA, clientCA testCA, maxVersion uint16) string {
	t.Helper()
	certPEM, keyPEM := serverCA.issue(t, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(clientCA.cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{pair}, ClientCAs: pool,
		ClientAuth: tls.RequireAndVerifyClientCert, MaxVersion: maxVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); c.Close() }()
		}
	}()
	return "ssl://" + ln.Addr().String()
}

func startTLSAgainst(t *testing.T, broker string, trusted testCA, clientCert, clientKey []byte) *Adapter {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := DefaultConfig()
	cfg.Broker, cfg.Tenant, cfg.DeviceID = broker, "acme", "pi-1"
	cfg.TLSCA = write("ca.pem", trusted.pem)
	cfg.TLSCert, cfg.TLSKey = write("crt.pem", clientCert), write("key.pem", clientKey)
	cfg.PublishStateInterval, cfg.PublishHealthInterval = 0, 0
	cfg.LWTEnabled = false
	a := New(cfg, plainHandler{})
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	return a
}

// TestACertificateTheBrokerRefusesIsARefusedIdentity: a broker that will not
// accept the device's certificate refuses it in the TLS handshake, before
// any CONNACK. That used to be retried like a network outage, at full pace
// and with nothing saying the identity was the problem.
func TestACertificateTheBrokerRefusesIsARefusedIdentity(t *testing.T) {
	for name, version := range map[string]uint16{"TLS 1.2": tls.VersionTLS12, "TLS 1.3": tls.VersionTLS13} {
		t.Run(name, func(t *testing.T) {
			waits, _ := stepSleeps(t)
			fixJitter(t, 0.5)
			brokerCA, deviceCA, strangerCA := newTestCA(t, "broker"), newTestCA(t, "devices"), newTestCA(t, "stranger")
			broker := mtlsBroker(t, brokerCA, deviceCA, version)
			cert, key := strangerCA.issue(t, "pi-1", x509.ExtKeyUsageClientAuth)
			a := startTLSAgainst(t, broker, brokerCA, cert, key)

			if d, want := nextWait(t, waits), rejectedRetry/2+rejectedRetry/4; d != want {
				t.Errorf("waited %s, want the refused-identity pace %s", d, want)
			}
			if !a.IdentityRejected() {
				t.Error("the identity is not reported as refused")
			}
		})
	}
}

// TestABrokerWeDoNotTrustIsNotARefusedIdentity: refusing the broker's
// certificate is our decision about the broker, not its about us.
func TestABrokerWeDoNotTrustIsNotARefusedIdentity(t *testing.T) {
	waits, _ := stepSleeps(t)
	fixJitter(t, 0.5)
	brokerCA, deviceCA, otherCA := newTestCA(t, "broker"), newTestCA(t, "devices"), newTestCA(t, "other")
	broker := mtlsBroker(t, brokerCA, deviceCA, tls.VersionTLS13)
	cert, key := deviceCA.issue(t, "pi-1", x509.ExtKeyUsageClientAuth)
	a := startTLSAgainst(t, broker, otherCA, cert, key)

	nextWait(t, waits)
	if a.IdentityRejected() {
		t.Error("an untrusted broker was reported as refusing our identity")
	}
}
