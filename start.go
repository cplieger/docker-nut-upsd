package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cplieger/docker-nut-upsd/internal/host"
	"github.com/cplieger/docker-nut-upsd/internal/lead"
	"github.com/cplieger/docker-nut-upsd/internal/nutconf"
	"github.com/cplieger/docker-nut-upsd/internal/secret"
	"github.com/cplieger/docker-nut-upsd/internal/settings"
	"github.com/cplieger/docker-nut-upsd/internal/upsd"
	"github.com/cplieger/go/core/filesafe"
)

// busSocket is the host's D-Bus, mounted by an operator who lets the container
// power the host off.
const busSocket = "/run/dbus/system_bus_socket"

// start leads NUT until ctx ends, and answers the container's exit code.
func start(ctx context.Context, log *slog.Logger) int {
	s, err := settings.Load(os.LookupEnv)
	if err != nil {
		log.Error("a setting stops the start", "err", err.Error())
		return 1
	}
	l, err := prepare(ctx, s, log)
	if err != nil {
		log.Error("the start failed", "err", err.Error())
		return 1
	}
	return l.Run(ctx)
}

// prepare writes NUT's files and answers who leads it.
func prepare(ctx context.Context, s *settings.Settings, log *slog.Logger) (*lead.Lead, error) {
	group, err := groupID("nut")
	if err != nil {
		return nil, err
	}
	own, err := readOwn(ctx, log)
	if err != nil {
		return nil, err
	}
	conf := upsConf{Drivers: []driver{{Name: s.UPSName, Program: s.UPSDriver, Port: s.UPSPort}}, Tries: 1, Pause: 5 * time.Second, StateDir: stateDir}
	if data, ok := own["ups.conf"]; ok {
		if conf, err = parseUPSConf(data, s.UPSName); err != nil {
			return nil, err
		}
	}
	// NUT takes the variable first (common/common.c, dflt_statepath).
	conf.StateDir = cmp.Or(os.Getenv("NUT_STATEPATH"), conf.StateDir)
	if err := clean(ctx, conf.StateDir, log); err != nil {
		return nil, err
	}
	h := &host.Host{
		Life: context.WithoutCancel(ctx), Upsd: upsd.Client{Addr: s.UpsdAddr(), UPS: s.UPSName}, StateDir: conf.StateDir, PowerdownFlag: powerdownFlag,
		Drivers: map[string]string{}, Group: group, Log: log,
	}
	l := &lead.Lead{System: h, Settings: s, Tries: conf.Tries, Pause: conf.Pause, Limits: map[string]time.Duration{}, Log: log}
	for _, d := range conf.Drivers {
		h.Drivers[d.Name] = d.Program
		l.Drivers = append(l.Drivers, d.Name)
		l.Limits[d.Name] = d.Limit
		l.USB = l.USB || settings.NeedsUSB(d.Program, d.Port)
	}
	if err := mounts(s, l.USB); err != nil {
		return nil, err
	}
	if !l.USB {
		log.Info("non-USB transport; skipping USB bus group setup")
	}
	if err := writeConf(ctx, s, own, group, log); err != nil {
		return nil, err
	}
	l.Certificate = served(ctx, upsdConf)
	news := &feed{}
	l.Report = news.send
	h.ExporterReady = news.ready.Load
	h.Exporter = func() (*exec.Cmd, error) { return exporterCommand(h.Life, s, news) }
	return l, nil
}

// mounts refuses a start that lacks something of the host.
func mounts(s *settings.Settings, usb bool) error {
	if _, err := os.Stat("/dev/bus/usb"); usb && err != nil {
		return errors.New("/dev/bus/usb not found. A USB driver needs it: mount the host's /dev/bus/usb, or set UPS_PORT to the device of a serial UPS")
	}
	if info, err := os.Stat(busSocket); s.PowerOffHost && (err != nil || info.Mode().Type() != fs.ModeSocket) {
		return errors.New("SHUTDOWN_ON_BATTERY_CRITICAL is on, and the host's D-Bus socket is not mounted at " + busSocket)
	}
	return nil
}

// clean removes what an earlier run in the same container left. Process numbers
// begin anew, so an old PID file can name a program of today, and NUT would
// refuse to start beside it.
func clean(ctx context.Context, stateDir string, log *slog.Logger) error {
	pids, err := filepath.Glob(stateDir + "/*.pid")
	if err != nil {
		return err
	}
	for _, path := range append(pids, upsmonPID, powerdownFlag) {
		if was, err := secret.Withdraw(path); err != nil {
			return fmt.Errorf("a file of the last run cannot be removed: %w", err)
		} else if was {
			log.Info("removed a file of the last run", "path", path)
		}
	}
	for _, dir := range []string{configDir, rootDir} {
		if _, err := filesafe.CleanupStaleTemps(ctx, dir, time.Nanosecond, filesafe.WithLogger(log)); err != nil {
			log.Warn("half-written files of the last run stay", "dir", dir, "err", err.Error())
		}
	}
	return nil
}

// ownFiles are the files an operator can mount as <name>.user in place of ours.
var ownFiles = []string{"ups.conf", "upsd.conf", "upsd.users", "upsmon.conf"}

// readOwn reads the operator's own files.
func readOwn(ctx context.Context, log *slog.Logger) (map[string][]byte, error) {
	own := make(map[string][]byte)
	mounted, err := filepath.Glob(configDir + "/*.user")
	if err != nil {
		return nil, err
	}
	for _, path := range mounted {
		file := filepath.Base(path)
		name := strings.TrimSuffix(file, ".user")
		info, err := os.Stat(path)
		switch {
		case !slices.Contains(ownFiles, name):
			log.Warn("mounted file is none this image uses", "file", file, "uses", strings.Join(ownFiles, ".user, ")+".user")
			continue
		case errors.Is(err, fs.ErrNotExist):
			log.Warn("mounted file is a link that leads nowhere, so the image writes its own", "file", file)
			continue
		case err != nil:
			return nil, fmt.Errorf("the mounted %s cannot be read: %w", file, err)
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("the mounted %s is not a file. Docker makes a folder there when the file on the host is missing", file)
		}
		data, err := filesafe.ReadBounded(ctx, path, 1<<20)
		if err != nil {
			return nil, fmt.Errorf("the mounted %s cannot be read: %w", file, err)
		}
		own[name] = data
		log.Info("using mounted "+file, "file", file)
	}
	return own, nil
}

type driver struct {
	Name, Program, Port string
	// Limit is how long one try to start it may take, 0 for our own limit.
	Limit time.Duration
}

// upsConf is what we need to know of an ups.conf.
type upsConf struct {
	Drivers []driver
	Tries   int
	Pause   time.Duration
	// Limit is that of a driver without one of its own.
	Limit time.Duration
	// StateDir is where the drivers open their sockets.
	StateDir string
}

// parseUPSConf reads an operator's own ups.conf as far as we start by it. NUT
// itself reads the file, and says what is wrong with the rest.
func parseUPSConf(data []byte, watched string) (upsConf, error) {
	c := upsConf{Tries: 1, Pause: 5 * time.Second, StateDir: stateDir}
	found := false
	for in := bufio.NewScanner(bytes.NewReader(data)); in.Scan(); {
		line, _, _ := strings.Cut(in.Text(), "#")
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "["); ok {
			name = strings.TrimSpace(strings.TrimSuffix(name, "]"))
			c.Drivers = append(c.Drivers, driver{Name: name, Port: "auto", Limit: c.Limit})
			found = found || name == watched
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		c.set(strings.TrimSpace(key), strings.Trim(strings.TrimSpace(value), `"`))
	}
	if !found {
		return c, fmt.Errorf("the mounted ups.conf.user has no section [%s]. UPS_NAME must be the name of a UPS in it", watched)
	}
	return c, nil
}

// set takes one line, in the section of the last driver or above the first one.
func (c *upsConf) set(key, value string) {
	n, err := strconv.Atoi(value)
	number := err == nil && n >= 0
	if key == "maxstartdelay" && number {
		limit := &c.Limit
		if last := len(c.Drivers) - 1; last >= 0 {
			limit = &c.Drivers[last].Limit
		}
		*limit = time.Duration(n) * time.Second
		return
	}
	if last := len(c.Drivers) - 1; last >= 0 {
		switch d := &c.Drivers[last]; key {
		case "driver":
			d.Program = value
		case "port":
			d.Port = value
		}
		return
	}
	switch {
	case strings.EqualFold(key, "statepath"):
		c.StateDir = value
	case key == "maxretry" && number:
		c.Tries = max(n, 1)
	case key == "retrydelay" && number:
		c.Pause = time.Duration(n) * time.Second
	}
}

// writeConf writes the four files of NUT, the operator's own ones as they are.
func writeConf(ctx context.Context, s *settings.Settings, own map[string][]byte, group int, log *slog.Logger) error {
	install := func(ctx context.Context, path string, data []byte) error { return install(ctx, path, data, group) }
	in := &nutconf.Input{
		Settings:        s,
		ShutdownCommand: programs + logOnlyName, NotifyCommand: programs + notifyName, PowerdownFlag: powerdownFlag,
	}
	_, in.OwnUsers = own["upsd.users"]
	_, in.OwnMonitor = own["upsmon.conf"]
	if s.PowerOffHost {
		in.ShutdownCommand = programs + powerOffName
	}
	announce(s, own, log)

	var err error
	if in.Certificate, err = certificate(ctx, s, install, log); err != nil {
		return err
	}
	passwords(ctx, in, log)
	for name, text := range map[string]string{"ups.conf": in.UPS(), "upsd.conf": in.Upsd(), "upsd.users": in.Users(), "upsmon.conf": in.Monitor()} {
		data, mounted := own[name]
		if !mounted {
			data = []byte(text)
		}
		if err := install(ctx, filepath.Join(configDir, name), data); err != nil {
			return fmt.Errorf("%s cannot be written: %w", name, err)
		}
	}
	return nil
}

func certificate(ctx context.Context, s *settings.Settings, install func(context.Context, string, []byte) error, log *slog.Logger) (string, error) {
	c := &secret.Certificate{
		Mounted: configDir + "/upsd.pem", ServeMounted: configDir + "/upsd-mounted.pem",
		Kept: rootDir + "/upsd-selfsigned.pem", ServeKept: configDir + "/upsd-selfsigned.pem",
		Install: install, Log: log,
	}
	if !s.APITLS {
		return "", c.WithdrawAll()
	}
	return c.Provide(ctx)
}

// certFile is the PEM that upsd reads by its file conf, an operator's own one
// too, and empty for none.
func certFile(ctx context.Context, conf string) string {
	text, err := filesafe.ReadBounded(ctx, conf, 1<<20)
	if err != nil {
		return ""
	}
	var file string
	for line := range strings.Lines(string(text)) {
		line, _, _ = strings.Cut(line, "#")
		word, value, _ := strings.Cut(strings.ReplaceAll(strings.TrimSpace(line), "\t", " "), " ")
		if word == "CERTFILE" {
			file = strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return file
}

// served is the certificate that upsd reads by its file conf, nil for none. upsd
// keeps it until it ends, whatever becomes of the PEM. One that cannot be read
// ends upsd at its start, and upsd says why.
func served(ctx context.Context, conf string) *x509.Certificate {
	data, err := filesafe.ReadBounded(ctx, certFile(ctx, conf), 1<<20)
	if err != nil {
		return nil
	}
	leaf, err := secret.Leaf(data)
	if err != nil {
		return nil
	}
	return leaf
}

// passwords gives in the two passwords the image makes itself, where its files
// need them, and drops a kept one that they do not.
func passwords(ctx context.Context, in *nutconf.Input, log *slog.Logger) {
	const admin, local = rootDir + "/admin_password", rootDir + "/local_upsmon_password"
	in.Admin = in.AdminPassword.Value.Reveal()
	switch {
	case in.OwnUsers:
		drop(admin, log)
	case in.Admin == "":
		in.Admin = secret.Password(ctx, admin, "admin", log)
	}
	if in.OwnUsers || in.OwnMonitor {
		drop(local, log)
	} else {
		in.Local = secret.Password(ctx, local, settings.LocalUser, log)
	}
	if in.OwnUsers != in.OwnMonitor {
		log.Warn("only one of upsd.users.user and upsmon.conf.user is mounted, so the image's own half uses API_USER as upsmon's primary account; the mounted file must name the same account and password, or a forced shutdown is refused",
			"user", in.APIUser)
	}
	weak(in.APIPassword, log)
	weak(in.AdminPassword, log)
}

func drop(kept string, log *slog.Logger) {
	if _, err := secret.Withdraw(kept); err != nil {
		log.Warn("the kept password of an account that is gone stays", "path", kept, "err", err.Error())
	}
}

func weak(p settings.Password, log *slog.Logger) {
	if p.Value.Reveal() == "" {
		return
	}
	for _, fault := range p.Weak() {
		log.Warn(p.Source+" "+fault, "var", p.Source)
	}
}

// install writes a file that root and the group nut can read.
func install(ctx context.Context, path string, data []byte, group int) error {
	if _, err := filesafe.WriteFile(ctx, path, data, filesafe.WithMode(0o600)); err != nil {
		return err
	}
	return errors.Join(os.Chown(path, 0, group), os.Chmod(path, 0o640))
}

func groupID(name string) (int, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, fmt.Errorf("the image has no group %s: %w", name, err)
	}
	return strconv.Atoi(g.Gid)
}

// exporterCommand runs this program again as the metrics exporter.
func exporterCommand(ctx context.Context, s *settings.Settings, news *feed) (*exec.Cmd, error) {
	states, ready, err := news.open()
	if err != nil {
		return nil, err
	}
	//nolint:gosec,nolintlint // our own program and judged settings
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "exporter",
		"-listen", net.JoinHostPort(s.MetricsAddress, strconv.Itoa(s.MetricsPort)),
		"-upsd", s.UpsdAddr(), "-ups", s.UPSName, "-host-poweroff="+strconv.FormatBool(s.PowerOffHost), "-user", "nut")
	cmd.ExtraFiles = []*os.File{states, ready}
	return cmd, nil
}
