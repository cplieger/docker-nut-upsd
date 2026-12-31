// Package upsd asks NUT's server about a UPS.
package upsd

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// ErrNoData is a well-formed upsd ERR reply (errReply), such as DATA-STALE
// or DRIVER-NOT-CONNECTED: the server is up and the UPS data is not usable.
var ErrNoData = errors.New("upsd has no usable data for the UPS")

const (
	// Timeout bounds one question to upsd.
	Timeout = 3 * time.Second
	// maxVarLines bounds one LIST VAR answer; a driver reports well under 200.
	maxVarLines = 4096
	maxLineLen  = 4096
)

// Client reads one UPS's variables from upsd over the NUT network
// protocol (RFC 9271), one connection per read.
type Client struct {
	Addr string
	UPS  string
}

// Vars returns every variable upsd holds for the UPS. It wraps ErrNoData
// when upsd answered with an ERR reply; any other error means upsd did not
// answer the protocol.
func (c Client) Vars(ctx context.Context) (map[string]string, error) {
	var vars map[string]string
	err := c.exchange(ctx, "LIST VAR "+c.UPS, func(r *bufio.Reader) (err error) {
		vars, err = readVarList(r, c.UPS)
		return err
	})
	return vars, err
}

// Status asks upsd for ups.status alone, so the answer is one line whatever the
// UPS's inventory. Its error is Vars's. "WAIT" is no status: upsd says it until
// the driver has told it everything.
func (c Client) Status(ctx context.Context) error {
	return c.exchange(ctx, "GET VAR "+c.UPS+" ups.status", func(r *bufio.Reader) error {
		status, err := readVar(r, c.UPS, "ups.status")
		if err == nil && status == "WAIT" {
			return fmt.Errorf("%w yet", ErrNoData)
		}
		return err
	})
}

// Certificates asks upsd for TLS, RFC 9271 section 4.2.10, and answers the
// certificates it shows every client, none when it offers no TLS.
func (c Client) Certificates(ctx context.Context) ([]*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	conn, err := c.send(ctx, "STARTTLS")
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	line, err := readLine(bufio.NewReaderSize(conn, maxLineLen))
	if err != nil {
		return nil, err
	}
	if isErr, err := errReply(line); errors.Is(err, ErrNoData) {
		return nil, nil
	} else if isErr {
		return nil, err
	}
	if !strings.HasPrefix(line, "OK STARTTLS") {
		return nil, fmt.Errorf("unexpected upsd reply %q", line)
	}
	//nolint:gosec // The certificate is looked at, and nothing is sent that needs trust.
	secured := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
	defer secured.Close()
	if err := secured.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("start TLS with upsd: %w", err)
	}
	_, _ = fmt.Fprint(secured, "LOGOUT\n")
	return secured.ConnectionState().PeerCertificates, nil
}

// exchange sends one command, reads its answer with read, and logs out after a
// well-formed one.
func (c Client) exchange(ctx context.Context, cmd string, read func(*bufio.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	conn, err := c.send(ctx, cmd)
	if err != nil {
		return err
	}
	defer conn.Close()
	err = read(bufio.NewReaderSize(conn, maxLineLen))
	if err == nil || errors.Is(err, ErrNoData) {
		_, _ = fmt.Fprint(conn, "LOGOUT\n")
	}
	return err
}

// send sends one command on a fresh connection, which ends with ctx's deadline.
func (c Client) send(ctx context.Context, cmd string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.Addr)
	if err != nil {
		return nil, fmt.Errorf("connect to upsd: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err = fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("send to upsd: %w", err)
	}
	return conn, nil
}

// errReply reads line as an error reply, RFC 9271 section 4.3.2: ERR
// <error-name> [<extra>], the name one word of A-Z and hyphen. It wraps
// ErrNoData for a well-formed one; isErr is false for a line that is not ERR.
func errReply(line string) (isErr bool, err error) {
	rest, isErr := strings.CutPrefix(line, "ERR ")
	if !isErr {
		return false, nil
	}
	name, _, _ := strings.Cut(rest, " ")
	if name == "" || strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ-") != "" {
		return true, fmt.Errorf("malformed upsd ERR reply %q", line)
	}
	return true, fmt.Errorf("%w: %s", ErrNoData, name)
}

// readVar parses the answer to GET VAR <ups> <name>, RFC 9271: one VAR line
// for that variable, or one ERR line.
func readVar(r *bufio.Reader, ups, want string) (string, error) {
	line, err := readLine(r)
	if err != nil {
		return "", err
	}
	if isErr, replyErr := errReply(line); isErr {
		return "", replyErr
	}
	name, value, err := parseVarLine(line, ups)
	if err != nil {
		return "", err
	}
	if name != want {
		return "", fmt.Errorf("upsd answered GET VAR %s with %s", want, name)
	}
	return value, nil
}

// readVarList parses the answer to LIST VAR <ups>, RFC 9271:
// BEGIN LIST VAR, one VAR line per variable, END LIST VAR, or one ERR line.
func readVarList(r *bufio.Reader, ups string) (map[string]string, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, err
	}
	if isErr, replyErr := errReply(line); isErr {
		return nil, replyErr
	}
	if line != "BEGIN LIST VAR "+ups {
		return nil, fmt.Errorf("unexpected upsd reply %q", line)
	}
	vars := make(map[string]string)
	for range maxVarLines {
		line, err := readLine(r)
		if err != nil {
			return nil, err
		}
		if line == "END LIST VAR "+ups {
			return vars, nil
		}
		name, value, err := parseVarLine(line, ups)
		if err != nil {
			return nil, err
		}
		vars[name] = value
	}
	return nil, fmt.Errorf("upsd listed more than %d variables", maxVarLines)
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", fmt.Errorf("upsd line longer than %d bytes", maxLineLen)
		}
		return "", fmt.Errorf("read upsd reply: %w", err)
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// parseVarLine splits VAR <ups> <name> "<value>", where the value escapes a
// double quote and a backslash with a backslash (RFC 9271).
func parseVarLine(line, ups string) (name, value string, err error) {
	rest, ok := strings.CutPrefix(line, "VAR "+ups+" ")
	if !ok {
		return "", "", fmt.Errorf("unexpected upsd line %q", line)
	}
	name, quoted, ok := strings.Cut(rest, " ")
	if !ok || name == "" || len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return "", "", fmt.Errorf("malformed upsd VAR line %q", line)
	}
	var b strings.Builder
	body := quoted[1 : len(quoted)-1]
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			i++
		}
		b.WriteByte(body[i])
	}
	return name, b.String(), nil
}
