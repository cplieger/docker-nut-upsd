package secret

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
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/cplieger/go/core/filesafe"
)

const (
	ownValidity = 825 * 24 * time.Hour
	maxPEM      = 1 << 20
)

// Certificate finds the PEM that upsd serves: the operator's, or one the image
// makes. upsd reads it as the user nut, so it gets a copy of either.
type Certificate struct {
	// Mounted is where the operator mounts one, and ServeMounted its copy.
	Mounted, ServeMounted string
	// Kept is the image's own, and ServeKept its copy.
	Kept, ServeKept string
	// Install writes a file that root and the group nut can read.
	Install func(ctx context.Context, path string, data []byte) error
	Log     *slog.Logger
}

// Provide installs the certificate and answers the path upsd gets, and removes
// the other copy, so nothing serves a key of an earlier start. It fails rather
// than let upsd serve clear text.
func (c *Certificate) Provide(ctx context.Context) (path string, err error) {
	data, err := c.mounted(ctx)
	if err != nil {
		return "", err
	}
	path, other := c.ServeMounted, c.ServeKept
	if data == nil {
		path, other = other, path
		if data, err = c.own(ctx); err != nil {
			return "", err
		}
	}
	if err := c.Install(ctx, path, data); err != nil {
		return "", fmt.Errorf("the certificate cannot be copied to %s: %w", path, err)
	}
	c.Log.Info("TLS certificate ready", "certfile", path, "mounted", path == c.ServeMounted, "fingerprint", fingerprint(data))
	return path, c.withdraw(other)
}

// WithdrawAll removes both copies, for a start without TLS.
func (c *Certificate) WithdrawAll() error {
	return errors.Join(c.withdraw(c.ServeMounted), c.withdraw(c.ServeKept))
}

func (c *Certificate) withdraw(path string) error {
	was, err := Withdraw(path)
	if err != nil {
		return fmt.Errorf("the key of an earlier start cannot be removed: %w", err)
	}
	if was {
		c.Log.Info("removed the certificate copy this start does not use", "path", path)
	}
	return nil
}

// mounted is the operator's PEM, nil when there is none.
func (c *Certificate) mounted(ctx context.Context) ([]byte, error) {
	info, err := os.Stat(c.Mounted)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(c.Mounted); lerr == nil {
			c.Log.Warn("the mounted certificate is a link that leads nowhere, so the image uses its own", "path", c.Mounted)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the mounted certificate %s cannot be read: %w", c.Mounted, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file. Docker makes a folder there when the file on the host is missing", c.Mounted)
	}
	data, err := filesafe.ReadBounded(ctx, c.Mounted, maxPEM)
	if err != nil {
		return nil, fmt.Errorf("the mounted certificate %s cannot be read: %w", c.Mounted, err)
	}
	if err := check(data); err != nil {
		return nil, fmt.Errorf("the mounted certificate %s %w", c.Mounted, err)
	}
	return data, nil
}

// own is the image's own PEM, made anew when the kept one is damaged or in the
// last third of its life.
func (c *Certificate) own(ctx context.Context) ([]byte, error) {
	kept, err := filesafe.ReadBounded(ctx, c.Kept, maxPEM)
	if err == nil && check(kept) == nil && left(kept) > ownValidity/3 {
		return kept, nil
	}
	if err == nil {
		c.Log.Warn("the image's own certificate was damaged or in the last third of its life, so there is a new one; a client that trusts the old one needs it")
	}
	data, err := selfSigned(time.Now())
	if err != nil {
		return nil, fmt.Errorf("the image cannot make a certificate: %w", err)
	}
	if _, err := filesafe.WriteFile(ctx, c.Kept, data, filesafe.WithMode(0o600)); err != nil {
		c.Log.Warn("cannot keep the new certificate, so the next start makes another", "path", c.Kept, "err", err.Error())
	}
	return data, nil
}

func selfSigned(now time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	// A client that checks the certificate takes it as its own authority.
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "nut-upsd"}, DNSNames: []string{"nut-upsd"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(ownValidity),
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	// NUT wants the certificate first.
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})...), nil
}

// check refuses a file upsd could not serve. A key of a kind Go does not know
// passes, since OpenSSL knows more of them and upsd judges it at once.
func check(data []byte) error {
	certs, key := blocks(data)
	switch {
	case len(certs) == 0:
		return errors.New("holds no certificate")
	case key == nil:
		return errors.New("holds no private key. Put the certificate and its key into one file, the certificate first")
	case strings.Contains(key.Type, "ENCRYPTED") || strings.Contains(key.Headers["Proc-Type"], "ENCRYPTED"):
		return errors.New("has a private key with a passphrase, and nobody can type it")
	}
	if _, err := x509.ParseCertificate(certs[0].Bytes); err != nil {
		return fmt.Errorf("is damaged: %w", err)
	}
	if _, err := tls.X509KeyPair(data, data); err != nil && strings.Contains(err.Error(), "does not match") {
		return errors.New("has a private key that belongs to another certificate")
	}
	return nil
}

func blocks(data []byte) (certs []*pem.Block, key *pem.Block) {
	for {
		var b *pem.Block
		if b, data = pem.Decode(data); b == nil {
			return certs, key
		}
		switch {
		case b.Type == "CERTIFICATE":
			certs = append(certs, b)
		case strings.HasSuffix(b.Type, "PRIVATE KEY") && key == nil:
			key = b
		}
	}
}

// left is how long the certificate in data is still good.
func left(data []byte) time.Duration {
	leaf, err := Leaf(data)
	if err != nil {
		return 0
	}
	return time.Until(leaf.NotAfter)
}

// Leaf is the first certificate in data, the one upsd shows as its own.
func Leaf(data []byte) (*x509.Certificate, error) {
	certs, _ := blocks(data)
	if len(certs) == 0 {
		return nil, errors.New("holds no certificate")
	}
	return x509.ParseCertificate(certs[0].Bytes)
}

// Public is data without the private key.
func Public(data []byte) (out []byte) {
	certs, _ := blocks(data)
	for _, b := range certs {
		out = append(out, pem.EncodeToMemory(b)...)
	}
	return out
}

// fingerprint is the first certificate's SHA-256, as openssl writes it.
func fingerprint(data []byte) string {
	certs, _ := blocks(data)
	sum := sha256.Sum256(certs[0].Bytes)
	pairs := make([]string, len(sum))
	for i, b := range sum {
		pairs[i] = strings.ToUpper(hex.EncodeToString([]byte{b}))
	}
	return strings.Join(pairs, ":")
}
