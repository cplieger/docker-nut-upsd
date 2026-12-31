// Package host runs NUT's programs and asks the machine around them.
package host

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/lead"
	"github.com/cplieger/docker-nut-upsd/internal/upsd"
)

// Host is the machine NUT runs on.
type Host struct {
	Upsd upsd.Client
	// Life outlives every program: they end in their order, not with the signal
	// that ends us.
	Life context.Context
	// StateDir is NUT's folder for sockets, and PowerdownFlag the file upsmon
	// writes when it shuts the host down.
	StateDir, PowerdownFlag string
	// Drivers has the program of each UPS's driver, which its socket carries.
	Drivers map[string]string
	// Group is the group nut's number.
	Group int
	// Exporter starts the exporter, and ExporterReady says whether it listens.
	Exporter      func() (*exec.Cmd, error)
	ExporterReady func() bool
	Log           *slog.Logger
}

const (
	usbDevices = "/dev/bus/usb"
	driver     = "driver" // how the log names one
)

var _ lead.System = (*Host)(nil)

// StartDriver runs one driver. For a single name upsdrvctl replaces itself with
// the driver, so the process is the driver's own. The second F keeps the PID
// file, which a person's own upsdrvctl reads.
func (h *Host) StartDriver(name string) (lead.Process, error) {
	return h.start(exec.CommandContext(h.Life, "/usr/sbin/upsdrvctl", "-FF", "start", name), driver)
}

// StartUpsd runs NUT's server.
func (h *Host) StartUpsd() (lead.Process, error) {
	return h.start(exec.CommandContext(h.Life, "/usr/sbin/upsd", "-FF"), "upsd")
}

// StartUpsmon runs NUT's monitor. Its lines go out as they come, since the
// alert rules read them.
func (h *Host) StartUpsmon() (lead.Process, error) {
	return h.start(exec.CommandContext(h.Life, "/usr/sbin/upsmon", "-F"), "")
}

// StartExporter runs the metrics exporter.
func (h *Host) StartExporter() (lead.Process, error) {
	cmd, err := h.Exporter()
	if err != nil {
		return nil, err
	}
	return h.start(cmd, "")
}

// ExporterServes reports whether the exporter listens.
func (h *Host) ExporterServes() bool { return h.ExporterReady() }

// DriverServes reports whether the driver's socket takes a connection. A driver
// opens it once it has read the UPS.
func (h *Host) DriverServes(name string) bool {
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(h.Life, "unix", filepath.Join(h.StateDir, h.Drivers[name]+"-"+name))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// StopUpsmon asks upsmon's working half to end. The other half, our child, ends
// with it. Its number stands in a file that only root can write.
func (*Host) StopUpsmon(ctx context.Context) error {
	if out, err := output(ctx, "/usr/sbin/upsmon", "-c", "stop"); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// UpsdAnswers reports whether upsd speaks its protocol, whatever it knows of
// the UPS.
func (h *Host) UpsdAnswers(ctx context.Context) bool {
	err := h.Upsd.Status(ctx)
	return err == nil || errors.Is(err, upsd.ErrNoData)
}

// Fresh reports whether upsd has current data of the UPS.
func (h *Host) Fresh(ctx context.Context) bool { return h.Upsd.Status(ctx) == nil }

// Certificates are those upsd shows its clients.
func (h *Host) Certificates(ctx context.Context) ([]*x509.Certificate, error) {
	return h.Upsd.Certificates(ctx)
}

// ShareUSB lets the group nut open every USB device there is now.
func (h *Host) ShareUSB() error {
	bus, err := os.OpenRoot(usbDevices)
	if err != nil {
		return err
	}
	defer bus.Close()
	return fs.WalkDir(bus.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
		if err == nil {
			err = bus.Lchown(path, -1, h.Group)
		}
		// A device can leave the bus while we look.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

// PoweringOff reports whether upsmon has left its flag.
func (h *Host) PoweringOff() bool {
	_, err := os.Stat(h.PowerdownFlag)
	return err == nil
}

// CanPowerOff asks the host's logind.
func (*Host) CanPowerOff(ctx context.Context) error { return canPowerOff(ctx) }

// process is a started program.
type process struct {
	cmd  *exec.Cmd
	done chan struct{}
	code int
}

func (p *process) Done() <-chan struct{} { return p.done }
func (p *process) Code() int             { return p.code }

// Signal cannot reach another program: until Wait has returned, the number
// belongs to this one, and os.Process knows when it has. SIGKILL also ends what
// the program started: upsmon's own child, left alone, reports its parent's
// death as an event.
func (p *process) Signal(s os.Signal) {
	if s == syscall.SIGKILL && p.cmd.Process.Signal(syscall.Signal(0)) == nil {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
	_ = p.cmd.Process.Signal(s)
}

// start runs cmd. With a name each line it writes becomes a log line of ours,
// because a driver repeats texts of the device, which could look like one.
func (h *Host) start(cmd *exec.Cmd, name string) (lead.Process, error) {
	cmd.Env = append(environment(), cmd.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	var log io.Closer = io.NopCloser(nil)
	if name != "" {
		w := h.lines(name)
		cmd.Stdout, cmd.Stderr, log = w, w, w
	}
	// A program of its own that outlives it must not keep us waiting.
	cmd.WaitDelay = time.Second
	err := cmd.Start()
	for _, f := range cmd.ExtraFiles {
		_ = f.Close() // the program has its own copy now
	}
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = log.Close()
		p.code = exitCode(cmd.ProcessState)
		close(p.done)
	}()
	return p, nil
}

// exitCode is what a shell would say: 128 and the signal's number for a program
// that a signal ended.
func exitCode(s *os.ProcessState) int {
	if status, ok := s.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return s.ExitCode()
}

// environment is ours without the two passwords, which no part of NUT reads
// there. An operator's own NOTIFYCMD can need the rest.
func environment() []string {
	return slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "API_PASSWORD=") || strings.HasPrefix(v, "ADMIN_PASSWORD=")
	})
}

// lately holds what a driver said in the last hour.
type lately map[string]said

// said is when a text was logged, and how often it came since.
type said struct {
	at   time.Time
	more int
}

// again reports whether text was logged less than an hour ago. If not, more is how
// often it came since it was logged last.
func (l lately) again(text string) (again bool, more int) {
	last := l[text]
	if time.Since(last.at) < time.Hour {
		last.more++
		l[text] = last
		return true, 0
	}
	if len(l) == 100 {
		clear(l)
	}
	l[text] = said{at: time.Now()}
	return false, last.more
}

// lines logs what is written to it, line by line. The same words of a driver stand
// there once an hour, with how often they came: it repeats some at each poll, such
// as "is immutable" for a value that ups.conf overrides, and others show a bad cable.
func (h *Host) lines(program string) io.WriteCloser {
	say := func(text string, more int) {
		log := h.Log.With("program", program)
		if more > 0 {
			log = log.With("repeated", more)
		}
		log.Info(text)
	}
	r, w := io.Pipe()
	go func() {
		before := lately{}
		each(r, func(text string) {
			if program != driver {
				say(text, 0)
			} else if again, more := before.again(text); !again {
				say(text, more)
			}
		})
		for _, text := range slices.Sorted(maps.Keys(before)) {
			if more := before[text].more; more > 0 {
				say(text, more)
			}
		}
	}()
	return w
}

// each gives do every line of r that is not blank, until r ends.
func each(r io.Reader, do func(text string)) {
	in := bufio.NewReaderSize(r, 4096)
	for {
		line, _, err := in.ReadLine()
		if err != nil {
			return
		}
		if text := strings.ToValidUTF8(string(bytes.TrimSpace(line)), "?"); text != "" {
			do(text)
		}
	}
}

func output(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = environment()
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if len(out) > 512 {
		out = append(out[:509], "..."...)
	}
	return strings.TrimSpace(string(out)), err
}
