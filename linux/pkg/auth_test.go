package pkg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/Fred78290/cakeagent/cmd/types"
)

// Everything lives in the test's own temporary directory: no certificate of this machine is read or written.
type testCA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pem         []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)

	if err != nil {
		t.Fatal(err)
	}

	certificate, err := x509.ParseCertificate(der)

	if err != nil {
		t.Fatal(err)
	}

	return &testCA{certificate: certificate, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) issue(t *testing.T, usage x509.ExtKeyUsage) (certificatePEM, keyPEM []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, ca.certificate, &key.PublicKey, ca.key)

	if err != nil {
		t.Fatal(err)
	}

	encoded, err := x509.MarshalECPrivateKey(key)

	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encoded})
}

func (ca *testCA) clientCertificate(t *testing.T) *tls.Certificate {
	t.Helper()

	certificatePEM, keyPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	certificate, err := tls.X509KeyPair(certificatePEM, keyPEM)

	if err != nil {
		t.Fatal(err)
	}

	return &certificate
}

// hashFile is what the host writes in the guest for a password; the trailing line break is what a shell or PowerShell writes.
func hashFile(magicKey string) []byte {
	sum := sha256.Sum256([]byte(magicKey))

	return []byte(hex.EncodeToString(sum[:]) + "\n")
}

// startAuthServer serves the health service (a unary and a streaming call) behind the agent's server options.
func startAuthServer(t *testing.T, ca *testCA, magicKey string) string {
	t.Helper()

	return startAuthServerIn(t, t.TempDir(), ca, magicKey)
}

func startAuthServerIn(t *testing.T, dir string, ca *testCA, magicKey string) string {
	t.Helper()

	certificatePEM, keyPEM := ca.issue(t, x509.ExtKeyUsageServerAuth)
	cfg := &types.Config{
		CaCert:  filepath.Join(dir, "ca.pem"),
		TlsCert: filepath.Join(dir, "server.pem"),
		TlsKey:  filepath.Join(dir, "server.key"),
	}

	files := map[string][]byte{cfg.CaCert: ca.pem, cfg.TlsCert: certificatePEM, cfg.TlsKey: keyPEM}

	if magicKey != "" {
		files[filepath.Join(dir, MagicKeyHashFileName)] = hashFile(magicKey)
	}

	for path, data := range files {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	options, err := serverOptions(cfg)

	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	server := grpc.NewServer(options...)

	healthpb.RegisterHealthServer(server, health.NewServer())

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)

	return listener.Addr().String()
}

// call makes one unary and one streaming call, and returns their status codes.
func call(t *testing.T, address string, certificate *tls.Certificate, magicKey string) (codes.Code, codes.Code) {
	t.Helper()

	config := &tls.Config{InsecureSkipVerify: true} // The client side of the check is the host's business.

	if certificate != nil {
		// Presented whatever CA the server asks for, like the host's client.
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return certificate, nil }
	}

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(config)))

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if magicKey != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+magicKey)
	}

	client := healthpb.NewHealthClient(conn)
	_, unaryError := client.Check(ctx, &healthpb.HealthCheckRequest{})
	stream, streamError := client.Watch(ctx, &healthpb.HealthCheckRequest{})

	if streamError == nil {
		_, streamError = stream.Recv()
	}

	return status.Code(unaryError), status.Code(streamError)
}

func TestServerWithoutAMagicKeyKeepsMutualTLS(t *testing.T) {
	ca := newTestCA(t)
	address := startAuthServer(t, ca, "")

	if unary, stream := call(t, address, ca.clientCertificate(t), ""); unary != codes.OK || stream != codes.OK {
		t.Errorf("a trusted certificate was refused: %v %v", unary, stream)
	}

	for name, certificate := range map[string]*tls.Certificate{"no certificate": nil, "a foreign certificate": newTestCA(t).clientCertificate(t)} {
		if unary, stream := call(t, address, certificate, "anything"); unary == codes.OK || stream == codes.OK {
			t.Errorf("%s was accepted: %v %v", name, unary, stream)
		}
	}
}

func TestServerWithAMagicKey(t *testing.T) {
	ca := newTestCA(t)
	address := startAuthServer(t, ca, "s3cret")
	trusted := ca.clientCertificate(t)
	foreign := newTestCA(t).clientCertificate(t)

	for _, test := range []struct {
		name        string
		certificate *tls.Certificate
		magicKey    string
		want        codes.Code
	}{
		{"the key alone", nil, "s3cret", codes.OK},
		{"the key with a certificate of another CA", foreign, "s3cret", codes.OK},
		{"a trusted certificate without the key", trusted, "", codes.OK},
		{"a trusted certificate with a wrong key", trusted, "wrong", codes.OK},
		{"a wrong key alone", nil, "wrong", codes.Unauthenticated},
		{"the beginning of the key", nil, "s3cre", codes.Unauthenticated},
		{"a foreign certificate without the key", foreign, "", codes.Unauthenticated},
		{"what the guest holds instead of the key", nil, strings.TrimSpace(string(hashFile("s3cret"))), codes.Unauthenticated},
		{"nothing", nil, "", codes.Unauthenticated},
	} {
		if unary, stream := call(t, address, test.certificate, test.magicKey); unary != test.want || stream != test.want {
			t.Errorf("%s: unary %v, stream %v, want %v", test.name, unary, stream, test.want)
		}
	}
}

func TestServerCertificateIsNotAClientCertificate(t *testing.T) {
	ca := newTestCA(t)
	address := startAuthServer(t, ca, "s3cret")
	certificatePEM, keyPEM := ca.issue(t, x509.ExtKeyUsageServerAuth)
	certificate, err := tls.X509KeyPair(certificatePEM, keyPEM)

	if err != nil {
		t.Fatal(err)
	}

	if unary, stream := call(t, address, &certificate, ""); unary != codes.Unauthenticated || stream != codes.Unauthenticated {
		t.Errorf("a server certificate was taken for a client's: %v %v", unary, stream)
	}
}

// A cloned VM gets a key of its own while its agent is running.
func TestServerFollowsTheMagicKeyFile(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	address := startAuthServerIn(t, dir, ca, "first")

	if err := os.WriteFile(filepath.Join(dir, MagicKeyHashFileName), hashFile("second"), 0o600); err != nil {
		t.Fatal(err)
	}

	if unary, stream := call(t, address, nil, "second"); unary != codes.OK || stream != codes.OK {
		t.Errorf("the new key was refused: %v %v", unary, stream)
	}

	if unary, stream := call(t, address, nil, "first"); unary != codes.Unauthenticated || stream != codes.Unauthenticated {
		t.Errorf("the replaced key still works: %v %v", unary, stream)
	}

	if err := os.Remove(filepath.Join(dir, MagicKeyHashFileName)); err != nil {
		t.Fatal(err)
	}

	if unary, stream := call(t, address, nil, "second"); unary != codes.Unauthenticated || stream != codes.Unauthenticated {
		t.Errorf("a removed key still works: %v %v", unary, stream)
	}

	if unary, stream := call(t, address, ca.clientCertificate(t), ""); unary != codes.OK || stream != codes.OK {
		t.Errorf("a trusted certificate was refused without a key file: %v %v", unary, stream)
	}
}
