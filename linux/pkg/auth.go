package pkg

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/Fred78290/cakeagent/cmd/types"
	glog "github.com/sirupsen/logrus"
)

// MagicKeyHashFileName is the file, beside the server's TLS key, holding the SHA-256 (hexadecimal) of this VM's password.
// The host writes it when it installs the agent and keeps the password: reading what the guest holds, or the script or
// cloud-init seed that carried it, does not give access. It is not a flag, so a guest whose host does not know about it
// runs as before.
const MagicKeyHashFileName = "magic.sha256"

const authorizationPrefix = "Bearer "

// loadMagicKeyHash returns the hash of the password beside tlsKey, empty when there is none.
func loadMagicKeyHash(tlsKey string) (string, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(tlsKey), MagicKeyHashFileName))

	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("failed to read the magic key: %w", err)
	}

	hash := strings.ToLower(strings.TrimSpace(string(data)))

	if len(hash) != sha256.Size*2 {
		return "", fmt.Errorf("invalid magic key hash length: %d", len(hash))
	}

	if _, err := hex.DecodeString(hash); err != nil {
		return "", fmt.Errorf("invalid magic key hash: %w", err)
	}

	return hash, nil
}

// authenticator lets a call in with the VM's password, or with a client certificate of the CA.
type authenticator struct {
	// magicKeyHash reads the file at each call: a cloned VM gets its own password while its agent is already running.
	magicKeyHash func() string
	roots        *x509.CertPool
}

func (a *authenticator) hasMagicKey(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	hash := a.magicKeyHash()

	if !ok || hash == "" {
		return false
	}

	for _, value := range md.Get("authorization") {
		key, found := strings.CutPrefix(value, authorizationPrefix)

		if found {
			sum := sha256.Sum256([]byte(key))

			if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(hash)) == 1 {
				return true
			}
		}
	}

	return false
}

// verifyClientCertificate checks what the TLS stack checks with RequireAndVerifyClientCert. The handshake has already
// proved that the client holds the key of the certificate it presented.
func (a *authenticator) verifyClientCertificate(ctx context.Context) error {
	p, ok := peer.FromContext(ctx)

	if !ok {
		return errors.New("no peer")
	}

	info, ok := p.AuthInfo.(credentials.TLSInfo)

	if !ok || len(info.State.PeerCertificates) == 0 {
		return errors.New("no client certificate")
	}

	intermediates := x509.NewCertPool()

	for _, certificate := range info.State.PeerCertificates[1:] {
		intermediates.AddCert(certificate)
	}

	_, err := info.State.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         a.roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})

	return err
}

func (a *authenticator) authorize(ctx context.Context) error {
	if a.hasMagicKey(ctx) {
		return nil
	}

	if err := a.verifyClientCertificate(ctx); err != nil {
		return status.Errorf(codes.Unauthenticated, "neither the magic key nor a trusted client certificate: %v", err)
	}

	return nil
}

func (a *authenticator) unary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := a.authorize(ctx); err != nil {
		return nil, err
	}

	return handler(ctx, req)
}

func (a *authenticator) stream(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := a.authorize(stream.Context()); err != nil {
		return err
	}

	return handler(srv, stream)
}

// serverOptions secures the agent's server. With a magic key hash beside the TLS key, a client is let in with that password
// or, failing that, with a certificate of the CA. Without one, the certificate is required (mutual TLS).
func serverOptions(cfg *types.Config) ([]grpc.ServerOption, error) {
	if cfg.TlsCert == "" || cfg.TlsKey == "" || cfg.CaCert == "" {
		return nil, nil
	}

	certificate, err := tls.LoadX509KeyPair(cfg.TlsCert, cfg.TlsKey)

	if err != nil {
		return nil, fmt.Errorf("failed to read certificate files: %w", err)
	}

	ca, err := os.ReadFile(cfg.CaCert)

	if err != nil {
		return nil, fmt.Errorf("failed to read client ca cert: %w", err)
	}

	certPool := x509.NewCertPool()

	if !certPool.AppendCertsFromPEM(ca) {
		return nil, errors.New("failed to append client certs")
	}

	hash, err := loadMagicKeyHash(cfg.TlsKey)

	if err != nil {
		// Mutual TLS still works: an unreadable password must not leave the VM without an agent.
		glog.Warnf("%v, only client certificates are accepted", err)
	}

	config := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    certPool,
		RootCAs:      certPool,
		ServerName:   "localhost",
	}

	if hash == "" {
		return []grpc.ServerOption{grpc.Creds(credentials.NewTLS(config))}, nil
	}

	// A client with the password may present a certificate of another CA, or none: the handshake takes it and the
	// interceptors decide.
	config.ClientAuth = tls.RequestClientCert
	config.ClientCAs = nil

	tlsKey := cfg.TlsKey
	auth := &authenticator{
		magicKeyHash: func() string {
			hash, err := loadMagicKeyHash(tlsKey)

			if err != nil {
				glog.Warnf("%v", err)
			}

			return hash
		},
		roots: certPool,
	}

	return []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(config)),
		grpc.ChainUnaryInterceptor(auth.unary),
		grpc.ChainStreamInterceptor(auth.stream),
	}, nil
}
