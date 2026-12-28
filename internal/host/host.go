// Package host runs NUT's programs and asks the machine around them.
package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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

	upsmon *exec.Cmd
}

const usbDevices = "/dev/bus/usb"

var _ lead.System = (*Host)(nil)

// StartDriver runs one driver. For a single name upsdrvctl replaces itself with
// the driver, so the process is the driver's own. The second F keeps the PID
// file, which a person's own upsdrvctl reads.
func (h *Host) StartDriver(name string) (lead.Process, error) {
	return h.start(exec.CommandContext(h.Life, "/usr/sbin/upsdrvctl", "-FF", "start", name), "driver")
}

// StartUpsd runs NUT's server.
func (h *Host) StartUpsd() (lead.Process, error) {
	return h.start(exec.CommandContext(h.Life, "/usr/sbin/upsd", "-FF"), "upsd")
}

// StartUpsmon runs NUT's monitor. Its lines go out as they come, since the
// alert rules read them.
func (h *Host) StartUpsmon() (lead.Process, error) {
	h.upsmon = exec.CommandContext(h.Life, "/usr/sbin/upsmon", "-F")
	return h.start(h.upsmon, "")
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
// with it. "upsmon -c stop" would take the number from a file that the user nut
// may write.
func (h *Host) StopUpsmon() error {
	parent := h.upsmon.Process.Pid
	for _, pid := range children("/proc", parent, "upsmon") {
		half, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		// The handle stays with one process, so this look decides whose it is.
		if slices.Contains(children("/proc", parent, "upsmon"), pid) {
			return half.Signal(syscall.SIGTERM)
		}
	}
	return errors.New("its working half is gone")
}

// children lists the children of parent that are called name.
func children(proc string, parent int, name string) (pids []int) {
	files, _ := filepath.Glob(proc + "/[0-9]*/stat")
	for _, file := range files {
		stat, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// "7 (name) S 1 ...", and the name can hold brackets and spaces (proc(5)).
		open, shut := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
		if open < 0 || shut < open || string(stat[open+1:shut]) != name {
			continue
		}
		if fields := bytes.Fields(stat[shut+1:]); len(fields) < 2 || string(fields[1]) != strconv.Itoa(parent) {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file))); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// UpsdAnswers reports whether upsd speaks its protocol, whatever it knows of
// the UPS.
func (h *Host) UpsdAnswers(ctx context.Context) bool {
	err := h.Upsd.Status(ctx)
	return err == nil || errors.Is(err, upsd.ErrNoData)
}

// Fresh reports whether upsd has current data of the UPS.
func (h *Host) Fresh(ctx context.Context) bool { return h.Upsd.Status(ctx) == nil }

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

// environment is ours without the passwords, which no part of NUT reads there.
func environment() []string {
	var env []string
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); !strings.HasSuffix(name, "_PASSWORD") {
			env = append(env, v)
		}
	}
	return env
}

// lines logs what is written to it, line by line.
func (h *Host) lines(program string) io.WriteCloser {
	r, w := io.Pipe()
	go func() {
		in := bufio.NewReaderSize(r, 4096)
		for {
			line, _, err := in.ReadLine()
			if err != nil {
				return
			}
			if text := strings.ToValidUTF8(string(bytes.TrimSpace(line)), "?"); text != "" {
				h.Log.Info(text, "program", program)
			}
		}
	}()
	return w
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
