package upsd

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestCertificates(t *testing.T) {
	ends := time.Now().Add(9 * 24 * time.Hour).Truncate(time.Second)
	pair := selfSigned(t, ends)
	tests := []struct {
		name    string
		answer  string
		tls     bool
		want    int
		wantErr bool
	}{
		{name: "with TLS", answer: "OK STARTTLS\n", tls: true, want: 1},
		{name: "without TLS", answer: "ERR FEATURE-NOT-CONFIGURED\n"},
		{name: "another answer", answer: "OK\n", wantErr: true},
		{name: "no TLS after the word", answer: "OK STARTTLS\nhello\n", wantErr: true},
		{name: "no answer", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			asked := make(chan string, 2)
			go func() {
				defer close(asked)
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				asked <- line
				_, _ = conn.Write([]byte(tt.answer))
				if tt.tls {
					secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{pair}})
					line, _ = bufio.NewReader(secured).ReadString('\n')
					asked <- line
				}
			}()
			got, err := Client{Addr: ln.Addr().String(), UPS: "ups"}.Certificates(t.Context())
			if (err != nil) != tt.wantErr || len(got) != tt.want {
				t.Fatalf("%d certificates, error %v, want %d and an error: %v", len(got), err, tt.want, tt.wantErr)
			}
			if tt.want > 0 && !got[0].NotAfter.Equal(ends) {
				t.Errorf("the certificate ends %v, want %v", got[0].NotAfter, ends)
			}
			if line := <-asked; line != "STARTTLS\n" {
				t.Errorf("asked %q", line)
			}
			if tt.tls {
				if line := <-asked; line != "LOGOUT\n" {
					t.Errorf("said %q at the end, want LOGOUT", line)
				}
			}
		})
	}
}

func selfSigned(t *testing.T, ends time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: ends}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
