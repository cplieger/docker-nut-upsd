package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// errUPSData is a well-formed upsd ERR reply (errReply), such as DATA-STALE
// or DRIVER-NOT-CONNECTED: the server is up and the UPS data is not usable.
var errUPSData = errors.New("upsd has no usable data for the UPS")

const (
	upsdTimeout = 3 * time.Second
	// maxVarLines bounds one LIST VAR answer; a driver reports well under 200.
	maxVarLines = 4096
	maxLineLen  = 4096
)

// upsdClient reads one UPS's variables from upsd over the NUT network
// protocol (RFC 9271), one connection per read.
type upsdClient struct {
	addr string
	ups  string
}

// listVars returns every variable upsd holds for the UPS. It wraps errUPSData
// when upsd answered with an ERR reply; any other error means upsd did not
// answer the protocol.
func (c upsdClient) listVars(ctx context.Context) (map[string]string, error) {
	var vars map[string]string
	err := c.exchange(ctx, "LIST VAR "+c.ups, func(r *bufio.Reader) (err error) {
		vars, err = readVarList(r, c.ups)
		return err
	})
	return vars, err
}

// probeStatus asks upsd for ups.status alone, so the answer is one line
// whatever the UPS's inventory. Its error is listVars's.
func (c upsdClient) probeStatus(ctx context.Context) error {
	return c.exchange(ctx, "GET VAR "+c.ups+" ups.status", func(r *bufio.Reader) error {
		return readVar(r, c.ups, "ups.status")
	})
}

// exchange sends one command on a fresh connection, reads its answer with
// read, and logs out after a well-formed one.
func (c upsdClient) exchange(ctx context.Context, cmd string, read func(*bufio.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, upsdTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return fmt.Errorf("connect to upsd: %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err = fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		return fmt.Errorf("send to upsd: %w", err)
	}
	err = read(bufio.NewReaderSize(conn, maxLineLen))
	if err == nil || errors.Is(err, errUPSData) {
		_, _ = fmt.Fprint(conn, "LOGOUT\n")
	}
	return err
}

// errReply reads line as an error reply, RFC 9271 section 4.3.2: ERR
// <error-name> [<extra>], the name one word of A-Z and hyphen. It wraps
// errUPSData for a well-formed one; isErr is false for a line that is not ERR.
func errReply(line string) (isErr bool, err error) {
	rest, isErr := strings.CutPrefix(line, "ERR ")
	if !isErr {
		return false, nil
	}
	name, _, _ := strings.Cut(rest, " ")
	if name == "" || strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ-") != "" {
		return true, fmt.Errorf("malformed upsd ERR reply %q", line)
	}
	return true, fmt.Errorf("%w: %s", errUPSData, name)
}

// readVar parses the answer to GET VAR <ups> <name>, RFC 9271: one VAR line
// for that variable, or one ERR line.
func readVar(r *bufio.Reader, ups, want string) error {
	line, err := readLine(r)
	if err != nil {
		return err
	}
	if isErr, replyErr := errReply(line); isErr {
		return replyErr
	}
	name, _, err := parseVarLine(line, ups)
	if err != nil {
		return err
	}
	if name != want {
		return fmt.Errorf("upsd answered GET VAR %s with %s", want, name)
	}
	return nil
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
