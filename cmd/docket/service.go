package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// `docket service` manages one user service: a systemd unit on Linux, a LaunchAgent plist on
// macOS. It never uses sudo, writes only inside the user's own config directory, and replaces
// an existing file only when that file carries our marker (or --force backs it up first).
const (
	serviceUnitName  = "docket.service"
	launchdLabel     = "dev.docket.board"
	serviceMarker    = "# Managed by docket service install: this file is rewritten by docket."
	launchdMarker    = "<!-- Managed by docket service install: this file is rewritten by docket. -->"
	serviceLinesMax  = 2000
	serviceOutputMax = 2000
	serviceDirective = 0o700
	serviceFileMode  = 0o600
	serviceHealthTry = 24
	serviceHealthGap = 250 * time.Millisecond
)

type serviceRunner func(name string, arguments ...string) (string, error)

type serviceManager struct {
	unitDirectory string
	executable    string
	homeDirectory string
	goos          string
	lookPath      func(string) (string, error)
	run           serviceRunner
	health        func(origin string) error
	healthTry     int
	healthGap     time.Duration
	uid           int
	logPath       string
}

type serviceCommand struct {
	name          string
	arguments     []string
	ignoreFailure bool
}

func defaultServiceManager() (*serviceManager, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errors.New("Cannot determine the running executable")
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return nil, errors.New("Cannot resolve the running executable")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("Cannot determine the home directory")
	}
	unitDirectory, logPath := "", ""
	if runtime.GOOS == "darwin" {
		unitDirectory = filepath.Join(home, "Library", "LaunchAgents")
		logPath = filepath.Join(home, "Library", "Logs", "docket.log")
	} else {
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(home, ".config")
		}
		unitDirectory = filepath.Join(config, "systemd", "user")
	}
	return &serviceManager{
		unitDirectory: unitDirectory,
		logPath:       logPath,
		uid:           os.Getuid(),
		executable:    resolved,
		homeDirectory: home,
		goos:          runtime.GOOS,
		lookPath:      exec.LookPath,
		run: func(name string, arguments ...string) (string, error) {
			output, err := exec.Command(name, arguments...).CombinedOutput()
			return string(output), err
		},
		health:    probeHealth,
		healthTry: serviceHealthTry,
		healthGap: serviceHealthGap,
	}, nil
}

func probeHealth(origin string) error {
	command := apiCommand{server: origin, method: "GET", path: "/healthz", timeout: 5 * time.Second}
	_, err := command.request()
	return err
}

func (manager *serviceManager) supported() error {
	switch manager.goos {
	case "linux":
		if _, err := manager.lookPath("systemctl"); err != nil {
			return errors.New("docket service needs systemctl on PATH")
		}
		return nil
	case "darwin":
		if _, err := manager.lookPath("launchctl"); err != nil {
			return errors.New("docket service needs launchctl on PATH")
		}
		return nil
	default:
		return errors.New("docket service manages a user service and is available on Linux and macOS only")
	}
}

// darwin reports a LaunchAgent; everything else reads as the Linux unit.
func (manager *serviceManager) darwin() bool { return manager.goos == "darwin" }

func (manager *serviceManager) unitLabel() string {
	if manager.darwin() {
		return launchdLabel
	}
	return serviceUnitName
}

func (manager *serviceManager) marker() string {
	if manager.darwin() {
		return launchdMarker
	}
	return serviceMarker
}

func (manager *serviceManager) unitPath() string {
	if manager.darwin() {
		return filepath.Join(manager.homeDirectory, "Library", "LaunchAgents", launchdLabel+".plist")
	}
	return filepath.Join(manager.unitDirectory, serviceUnitName)
}

func (manager *serviceManager) domain() string {
	return "gui/" + strconv.Itoa(manager.uid)
}

func (manager *serviceManager) managerName() string {
	if manager.darwin() {
		return "launchd"
	}
	return "systemd"
}

func (manager *serviceManager) installed() (bool, bool, error) {
	payload, err := os.ReadFile(manager.unitPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, errors.New("Cannot read the existing service unit")
	}
	return true, strings.Contains(string(payload), manager.marker()), nil
}

func (manager *serviceManager) requireManaged(action string) error {
	installed, managed, err := manager.installed()
	if err != nil {
		return err
	}
	if !installed {
		return fmt.Errorf("No Docket service installed; run docket service install before docket service %s", action)
	}
	if !managed {
		return fmt.Errorf("That %s was not written by docket; inspect it, or run docket service install --force to back it up and replace it", filepath.Base(manager.unitPath()))
	}
	return nil
}

func serviceHelp() string {
	target := "~/.config/systemd/user/docket.service"
	activate := "then daemon-reload and enable --now"
	logs := "journalctl --user"
	if runtime.GOOS == "darwin" {
		target = "~/Library/LaunchAgents/" + launchdLabel + ".plist"
		activate = "then bootstrap it into your GUI session"
		logs = "tail ~/Library/Logs/docket.log"
	}
	return "Usage: docket service <install|status|start|stop|restart|logs|uninstall> [options]\n\n" +
		"install    write " + target + ", " + activate + "\n" +
		"           --database PATH   default ~/.local/share/docket/docket.sqlite\n" +
		"           --listen HOST:PORT default 127.0.0.1:7331\n" +
		"           --public-url URL  required for non-loopback listeners; defaults to http://LISTEN\n" +
		"           --force           back up an existing unit as NAME.bak-TIMESTAMP, then replace it\n" +
		"           --dry-run         print the generated unit without writing it\n" +
		"status     service state plus a /healthz probe\n" +
		"start      start the installed service\n" +
		"stop       stop the installed service\n" +
		"restart    restart the installed service and wait for health\n" +
		"logs       " + logs + "; --lines N (1-2000, default 200)\n" +
		"uninstall  stop, unload, and remove a service this command wrote\n\n" +
		"No sudo, no system-wide services, no writes outside your own config and log directories.\n" +
		"A foreign unit or plist is refused unless --force backs it up first.\n"
}

// activation loads the written service file and starts it.
func (manager *serviceManager) activation() []serviceCommand {
	if manager.darwin() {
		return []serviceCommand{
			{name: "launchctl", arguments: []string{"bootout", manager.domain() + "/" + launchdLabel}, ignoreFailure: true},
			{name: "launchctl", arguments: []string{"bootstrap", manager.domain(), manager.unitPath()}},
		}
	}
	return []serviceCommand{
		{name: "systemctl", arguments: []string{"--user", "daemon-reload"}},
		{name: "systemctl", arguments: []string{"--user", "enable", "--now", serviceUnitName}},
	}
}

// deactivation stops and unloads the service before its file is removed.
func (manager *serviceManager) deactivation() []serviceCommand {
	if manager.darwin() {
		return []serviceCommand{{name: "launchctl", arguments: []string{"bootout", manager.domain() + "/" + launchdLabel}, ignoreFailure: true}}
	}
	return []serviceCommand{{name: "systemctl", arguments: []string{"--user", "disable", "--now", serviceUnitName}}}
}

func (manager *serviceManager) reloadAfterRemove() (string, error) {
	if manager.darwin() {
		return "", nil
	}
	return manager.run("systemctl", "--user", "daemon-reload")
}

func (manager *serviceManager) simpleCommands(action string) []serviceCommand {
	if manager.darwin() {
		target := manager.domain() + "/" + launchdLabel
		switch action {
		case "start":
			return []serviceCommand{{name: "launchctl", arguments: []string{"bootstrap", manager.domain(), manager.unitPath()}}}
		case "stop":
			return []serviceCommand{{name: "launchctl", arguments: []string{"bootout", target}}}
		default:
			return []serviceCommand{{name: "launchctl", arguments: []string{"kickstart", "-k", target}}}
		}
	}
	return []serviceCommand{{name: "systemctl", arguments: []string{"--user", action, serviceUnitName}}}
}

func (manager *serviceManager) statusCommand() serviceCommand {
	if manager.darwin() {
		return serviceCommand{name: "launchctl", arguments: []string{"print", manager.domain() + "/" + launchdLabel}}
	}
	return serviceCommand{name: "systemctl", arguments: []string{"--user", "show", serviceUnitName, "--no-pager", "--property=ActiveState", "--property=SubState", "--property=MainPID"}}
}

// runServiceCommands stops at the first failure that is not explicitly ignorable.
func runServiceCommands(manager *serviceManager, commands []serviceCommand) (string, error) {
	for _, command := range commands {
		output, err := manager.run(command.name, command.arguments...)
		if err != nil && !command.ignoreFailure {
			return output, err
		}
	}
	return "", nil
}

func executeService(arguments []string, output, diagnostics io.Writer) int {
	if len(arguments) == 0 || arguments[0] == "--help" || arguments[0] == "-h" {
		if _, err := io.WriteString(output, serviceHelp()); err != nil {
			return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write service help"})
		}
		return 0
	}
	manager, err := defaultServiceManager()
	if err != nil {
		return emitFailure(diagnostics, err)
	}
	if err := manager.supported(); err != nil {
		return emitFailure(diagnostics, err)
	}
	result, err := runServiceAction(manager, arguments[0], arguments[1:])
	if err != nil {
		return emitFailure(diagnostics, err)
	}
	if interactiveOutput(output, []string{"service", arguments[0]}) {
		if _, err := io.WriteString(output, result.summary); err != nil {
			return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write service result"})
		}
		return 0
	}
	encoded, err := json.Marshal(result.value)
	if err != nil {
		return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot encode service result"})
	}
	if _, err := output.Write(append(encoded, '\n')); err != nil {
		return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write service result"})
	}
	return 0
}

type serviceResult struct {
	summary string
	value   map[string]any
}

func runServiceAction(manager *serviceManager, action string, arguments []string) (serviceResult, error) {
	switch action {
	case "install":
		return serviceInstall(manager, arguments)
	case "status":
		return serviceStatus(manager, arguments)
	case "start", "stop", "restart":
		return serviceSimple(manager, action, arguments)
	case "logs":
		return serviceLogs(manager, arguments)
	case "uninstall":
		return serviceUninstall(manager, arguments)
	default:
		return serviceResult{}, errors.New("Use docket service install|status|start|stop|restart|logs|uninstall")
	}
}

func serviceInstall(manager *serviceManager, arguments []string) (serviceResult, error) {
	flags := flag.NewFlagSet("docket service install", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	home, _ := os.UserHomeDir()
	database := filepath.Join(home, ".local", "share", "docket", "docket.sqlite")
	listen := "127.0.0.1:7331"
	flags.StringVar(&database, "database", database, "SQLite file the service should use")
	flags.StringVar(&listen, "listen", listen, "Address the service listens on")
	publicURL := flags.String("public-url", "", "Browser origin for the service")
	force := flags.Bool("force", false, "Back up and replace an existing unit")
	dryRun := flags.Bool("dry-run", false, "Print the generated unit without writing it")
	if err := flags.Parse(arguments); err != nil {
		return serviceResult{}, errors.New("Invalid install flags; use docket service --help")
	}
	if flags.NArg() != 0 {
		return serviceResult{}, errors.New("Use docket service install without extra arguments")
	}
	origin, err := serviceOrigin(listen, *publicURL)
	if err != nil {
		return serviceResult{}, err
	}
	absoluteDatabase, err := filepath.Abs(database)
	if err != nil {
		return serviceResult{}, errors.New("Cannot resolve the database path")
	}
	if err := checkServiceData(absoluteDatabase); err != nil {
		return serviceResult{}, err
	}
	unit := serviceUnit(manager, absoluteDatabase, listen, origin)
	if *dryRun {
		return serviceResult{summary: unit, value: map[string]any{"dry_run": true, "unit": unit, "path": manager.unitPath()}}, nil
	}
	installed, managed, err := manager.installed()
	if err != nil {
		return serviceResult{}, err
	}
	backup := ""
	if installed && !managed && !*force {
		return serviceResult{}, errors.New("A docket.service already exists and was not written by docket; inspect it, or run docket service install --force to back it up and replace it")
	}
	if err := os.MkdirAll(manager.unitDirectory, serviceDirective); err != nil {
		return serviceResult{}, fmt.Errorf("Cannot create %s", manager.unitDirectory)
	}
	if manager.darwin() {
		if err := os.MkdirAll(filepath.Dir(manager.logPath), serviceDirective); err != nil {
			return serviceResult{}, fmt.Errorf("Cannot create %s", filepath.Dir(manager.logPath))
		}
	}
	if installed && *force {
		backup = fmt.Sprintf("%s.bak-%s", manager.unitPath(), time.Now().UTC().Format("20060102T150405Z"))
		if err := copyFile(manager.unitPath(), backup); err != nil {
			return serviceResult{}, errors.New("Cannot back up the existing service unit; nothing was changed")
		}
	}
	if err := writeFileAtomic(manager.unitPath(), []byte(unit)); err != nil {
		return serviceResult{}, errors.New("Cannot write the service unit")
	}
	if output, err := runServiceCommands(manager, manager.activation()); err != nil {
		// A service the platform refuses must not stay loaded: undo our own write, keep any backup.
		_, _ = runServiceCommands(manager, manager.deactivation())
		_ = os.Remove(manager.unitPath())
		_, _ = manager.reloadAfterRemove()
		return serviceResult{}, fmt.Errorf("%s refused the unit, so it was rolled back: %s", manager.managerName(), bounded(output))
	}
	if err := waitForHealth(manager, origin); err != nil {
		return serviceResult{}, fmt.Errorf("Unit enabled but %s did not report healthy yet: %v. Inspect docket service status", origin, err)
	}
	summary := strings.Builder{}
	fmt.Fprintf(&summary, "Installed %s\n", manager.unitPath())
	if backup != "" {
		fmt.Fprintf(&summary, "  previous unit backed up to %s\n", backup)
	}
	fmt.Fprintf(&summary, "  %s serve --database %s --listen %s --public-url %s\n", manager.executable, absoluteDatabase, listen, origin)
	fmt.Fprintf(&summary, "  healthy at %s\n", origin)
	return serviceResult{summary: summary.String(), value: map[string]any{
		"installed": true, "unit": manager.unitPath(), "backup": backup, "platform": manager.goos,
		"executable": manager.executable, "database": absoluteDatabase, "listen": listen, "public_url": origin, "healthy": true,
	}}, nil
}

// serviceOrigin validates the browser origin the unit advertises.
func serviceOrigin(listen, publicURL string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || host == "" {
		return "", errors.New("Listen must be HOST:PORT, e.g. 127.0.0.1:7331")
	}
	if parsed, err := strconv.Atoi(port); err != nil || parsed <= 0 || parsed > 65535 {
		return "", errors.New("Listen port must be between 1 and 65535")
	}
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	origin := publicURL
	if origin == "" {
		if !loopback {
			return "", errors.New("A non-loopback --listen needs an explicit --public-url")
		}
		browserHost := host
		if browserHost == "127.0.0.1" || browserHost == "0.0.0.0" || browserHost == "::1" || browserHost == "::" {
			browserHost = "127.0.0.1"
		}
		origin = "http://" + net.JoinHostPort(browserHost, port)
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("Public URL must be an http(s) origin without credentials, path, query, or fragment")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// checkServiceData fails before writing a unit that would crash-loop on a bad path.
func checkServiceData(database string) error {
	directory := filepath.Dir(database)
	if err := os.MkdirAll(directory, serviceDirective); err != nil {
		return errors.New("Cannot create the database directory")
	}
	probe, err := os.CreateTemp(directory, ".docket-service-probe-")
	if err != nil {
		return errors.New("Database directory is not writable")
	}
	name := probe.Name()
	closeError := probe.Close()
	removeError := os.Remove(name)
	if closeError != nil || removeError != nil {
		return errors.New("Database directory is not writable")
	}
	information, err := os.Lstat(database)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("Cannot inspect the database file")
	}
	if !information.Mode().IsRegular() {
		return errors.New("Database path must be a regular file, not a symlink or special file")
	}
	ownership, ok := information.Sys().(*syscall.Stat_t)
	if !ok || ownership.Uid != uint32(os.Geteuid()) {
		return errors.New("Database file is owned by another user")
	}
	return nil
}

func serviceUnit(manager *serviceManager, database, listen, origin string) string {
	if manager.darwin() {
		return launchdPlist(manager, database, listen, origin)
	}
	workingDirectory := filepath.Dir(database)
	return serviceMarker + "\n" +
		"[Unit]\n" +
		"Description=Docket local ticket board\n" +
		"After=network-online.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"WorkingDirectory=" + systemdPath(workingDirectory) + "\n" +
		"ExecStart=" + systemdQuote(manager.executable) + " serve --database " + systemdQuote(database) + " --listen " + systemdQuote(listen) + " --public-url " + systemdQuote(origin) + "\n" +
		"Restart=on-failure\n" +
		"RestartSec=2\n" +
		"UMask=0077\n" +
		"NoNewPrivileges=yes\n" +
		"Environment=HOME=" + systemdQuote(manager.homeDirectory) + "\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
}

// launchdPlist mirrors the systemd unit: run at load, restart only on failure, private umask,
// and logs to a file because launchd has no journal.
func launchdPlist(manager *serviceManager, database, listen, origin string) string {
	workingDirectory := filepath.Dir(database)
	arguments := []string{manager.executable, "serve", "--database", database, "--listen", listen, "--public-url", origin}
	plist := strings.Builder{}
	plist.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	plist.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	plist.WriteString("<plist version=\"1.0\">\n")
	plist.WriteString(launchdMarker + "\n")
	plist.WriteString("<dict>\n")
	fmt.Fprintf(&plist, "\t<key>Label</key>\n\t<string>%s</string>\n", xmlEscape(launchdLabel))
	plist.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, argument := range arguments {
		fmt.Fprintf(&plist, "\t\t<string>%s</string>\n", xmlEscape(argument))
	}
	plist.WriteString("\t</array>\n")
	fmt.Fprintf(&plist, "\t<key>WorkingDirectory</key>\n\t<string>%s</string>\n", xmlEscape(workingDirectory))
	plist.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	plist.WriteString("\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	plist.WriteString("\t<key>ThrottleInterval</key>\n\t<integer>2</integer>\n")
	// launchd reads Umask as a decimal integer, so 63 is the 0077 an operator expects.
	plist.WriteString("\t<key>Umask</key>\n\t<integer>63</integer>\n")
	fmt.Fprintf(&plist, "\t<key>StandardOutPath</key>\n\t<string>%s</string>\n", xmlEscape(manager.logPath))
	fmt.Fprintf(&plist, "\t<key>StandardErrorPath</key>\n\t<string>%s</string>\n", xmlEscape(manager.logPath))
	plist.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	fmt.Fprintf(&plist, "\t\t<key>HOME</key>\n\t\t<string>%s</string>\n", xmlEscape(manager.homeDirectory))
	plist.WriteString("\t</dict>\n")
	plist.WriteString("</dict>\n")
	plist.WriteString("</plist>\n")
	return plist.String()
}

func xmlEscape(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;").Replace(value)
}

// systemdQuote keeps one ExecStart argument one argument; newlines would break the unit file.
func systemdQuote(value string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "\n", " ", "\r", " ", "\t", " ").Replace(value)
	return "\"" + escaped + "\""
}

// systemdPath escapes a value for directives such as WorkingDirectory=, which take a bare
// path: quotes there become part of the path, so spaces use systemd's C-style escape.
func systemdPath(value string) string {
	return strings.NewReplacer("\\", "\\\\", " ", "\\x20", "\t", "\\x09", "%", "%%", "\n", "", "\r", "").Replace(value)
}

func writeFileAtomic(path string, payload []byte) error {
	directory := filepath.Dir(path)
	temp, err := os.CreateTemp(directory, ".docket-unit-")
	if err != nil {
		return err
	}
	name := temp.Name()
	if err := temp.Chmod(serviceFileMode); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := temp.Write(payload); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

func copyFile(source, target string) error {
	payload, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(target, payload, serviceFileMode)
}

func waitForHealth(manager *serviceManager, origin string) error {
	var last error
	tries := manager.healthTry
	if tries <= 0 {
		tries = 1
	}
	for attempt := 0; attempt < tries; attempt++ {
		if last = manager.health(origin); last == nil {
			return nil
		}
		if attempt < tries-1 {
			time.Sleep(manager.healthGap)
		}
	}
	return last
}

func bounded(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > serviceOutputMax {
		return trimmed[:serviceOutputMax] + "…"
	}
	return trimmed
}

func serviceStatus(manager *serviceManager, arguments []string) (serviceResult, error) {
	flags := flag.NewFlagSet("docket service status", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return serviceResult{}, errors.New("Use docket service status without arguments")
	}
	installed, managed, err := manager.installed()
	if err != nil {
		return serviceResult{}, err
	}
	value := map[string]any{"installed": installed, "managed": managed, "unit": manager.unitPath(), "active": false}
	summary := strings.Builder{}
	if !installed {
		summary.WriteString("No Docket service installed. Run docket service install.\n")
		return serviceResult{summary: summary.String(), value: value}, nil
	}
	status := manager.statusCommand()
	output, err := manager.run(status.name, status.arguments...)
	if err != nil && !manager.darwin() {
		return serviceResult{}, fmt.Errorf("Cannot read the unit state: %s", bounded(output))
	}
	if err != nil {
		// launchctl print fails for a loaded-nowhere service; that is a state, not an error.
		output = ""
	}
	fields := parseServiceProperties(manager.goos, output)
	value["active"] = fields["ActiveState"] == "active"
	value["sub_state"] = fields["SubState"]
	value["pid"] = fields["MainPID"]
	summary.WriteString(fmt.Sprintf("%s: %s (%s), pid %s\n", manager.unitPath(), fields["ActiveState"], fields["SubState"], fields["MainPID"]))
	if fields["ActiveState"] == "active" {
		origin, originError := serviceOriginFromUnit(manager)
		if originError == nil {
			healthy := manager.health(origin) == nil
			value["public_url"] = origin
			value["healthy"] = healthy
			state := "unhealthy"
			if healthy {
				state = "healthy"
			}
			summary.WriteString(fmt.Sprintf("  %s at %s\n", state, origin))
		}
	}
	return serviceResult{summary: summary.String(), value: value}, nil
}

func parseServiceProperties(goos, output string) map[string]string {
	if goos == "darwin" {
		return parseLaunchdProperties(output)
	}
	return parseSystemdProperties(output)
}

func parseSystemdProperties(output string) map[string]string {
	fields := map[string]string{"ActiveState": "unknown", "SubState": "unknown", "MainPID": "0"}
	for _, line := range strings.Split(output, "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if found {
			fields[name] = value
		}
	}
	return fields
}

// launchctl print reports "state = running" and "pid = 4242" for a loaded agent.
func parseLaunchdProperties(output string) map[string]string {
	fields := map[string]string{"ActiveState": "not loaded", "SubState": "not loaded", "MainPID": "0"}
	for _, line := range strings.Split(output, "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(name) {
		case "state":
			fields["SubState"] = value
			if value == "running" {
				fields["ActiveState"] = "active"
			} else {
				fields["ActiveState"] = value
			}
		case "pid":
			fields["MainPID"] = value
		}
	}
	return fields
}

// serviceOriginFromUnit reads the service file so status probes the URL it advertises.
func serviceOriginFromUnit(manager *serviceManager) (string, error) {
	payload, err := os.ReadFile(manager.unitPath())
	if err != nil {
		return "", err
	}
	if manager.darwin() {
		const publicURLKey = "<string>--public-url</string>"
		index := strings.Index(string(payload), publicURLKey)
		if index < 0 {
			return "", errors.New("LaunchAgent has no recognisable public URL")
		}
		rest := string(payload)[index+len(publicURLKey):]
		opening := strings.Index(rest, "<string>")
		closing := strings.Index(rest, "</string>")
		if opening < 0 || closing < 0 || closing < opening+len("<string>") {
			return "", errors.New("LaunchAgent has no recognisable public URL")
		}
		value := rest[opening+len("<string>") : closing]
		parsed, err := url.Parse(strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&apos;", "'").Replace(value))
		if err != nil || parsed.Host == "" {
			return "", errors.New("LaunchAgent has no recognisable public URL")
		}
		return parsed.Scheme + "://" + parsed.Host, nil
	}
	for _, line := range strings.Split(string(payload), "\n") {
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		index := strings.Index(line, "--public-url ")
		if index < 0 {
			break
		}
		rest := strings.TrimSpace(line[index+len("--public-url "):])
		rest = strings.TrimPrefix(rest, "\"")
		if cut := strings.Index(rest, "\""); cut >= 0 {
			rest = rest[:cut]
		}
		if parsed, err := url.Parse(rest); err == nil && parsed.Host != "" {
			return parsed.Scheme + "://" + parsed.Host, nil
		}
	}
	return "", errors.New("Unit has no recognisable public URL")
}

func serviceSimple(manager *serviceManager, action string, arguments []string) (serviceResult, error) {
	flags := flag.NewFlagSet("docket service "+action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return serviceResult{}, fmt.Errorf("Use docket service %s without arguments", action)
	}
	if err := manager.requireManaged(action); err != nil {
		return serviceResult{}, err
	}
	output, err := runServiceCommands(manager, manager.simpleCommands(action))
	if err != nil && manager.darwin() && action == "restart" {
		// kickstart cannot revive an agent that stop unloaded; bootstrap does that.
		output, err = runServiceCommands(manager, []serviceCommand{{name: "launchctl", arguments: []string{"bootstrap", manager.domain(), manager.unitPath()}}})
	}
	if err != nil {
		return serviceResult{}, fmt.Errorf("%s %s failed: %s", manager.managerName(), action, bounded(output))
	}
	summary := fmt.Sprintf("%s %s\n", strings.ToUpper(action[:1])+action[1:], manager.unitLabel())
	value := map[string]any{"action": action, "unit": manager.unitPath(), "ok": true}
	if action == "start" || action == "restart" {
		if origin, originError := serviceOriginFromUnit(manager); originError == nil {
			if healthError := waitForHealth(manager, origin); healthError != nil {
				return serviceResult{}, fmt.Errorf("Unit %s but %s is not healthy: %v", action, origin, healthError)
			}
			summary += fmt.Sprintf("  healthy at %s\n", origin)
			value["healthy"] = true
			value["public_url"] = origin
		}
	}
	return serviceResult{summary: summary, value: value}, nil
}

func serviceLogs(manager *serviceManager, arguments []string) (serviceResult, error) {
	flags := flag.NewFlagSet("docket service logs", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	lines := flags.Int("lines", 200, "Journal lines to print")
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return serviceResult{}, errors.New("Use docket service logs [--lines N]")
	}
	if *lines < 1 || *lines > serviceLinesMax {
		return serviceResult{}, fmt.Errorf("--lines must be between 1 and %d", serviceLinesMax)
	}
	if err := manager.requireManaged("logs"); err != nil {
		return serviceResult{}, err
	}
	output, err := manager.readLogs(*lines)
	if err != nil {
		return serviceResult{}, err
	}
	return serviceResult{summary: output, value: map[string]any{"lines": *lines, "log": bounded(output)}}, nil
}

func (manager *serviceManager) readLogs(lines int) (string, error) {
	if !manager.darwin() {
		output, err := manager.run("journalctl", "--user", "-u", serviceUnitName, "-n", strconv.Itoa(lines), "--no-pager")
		if err != nil {
			return "", fmt.Errorf("journalctl failed: %s", bounded(output))
		}
		return output, nil
	}
	payload, err := os.ReadFile(manager.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("Cannot read %s", manager.logPath)
	}
	text := strings.TrimRight(string(payload), "\n")
	if text == "" {
		return "", nil
	}
	split := strings.Split(text, "\n")
	if len(split) > lines {
		split = split[len(split)-lines:]
	}
	return strings.Join(split, "\n") + "\n", nil
}

func serviceUninstall(manager *serviceManager, arguments []string) (serviceResult, error) {
	flags := flag.NewFlagSet("docket service uninstall", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return serviceResult{}, errors.New("Use docket service uninstall without arguments")
	}
	if err := manager.requireManaged("uninstall"); err != nil {
		return serviceResult{}, err
	}
	output, err := runServiceCommands(manager, manager.deactivation())
	if err != nil {
		return serviceResult{}, fmt.Errorf("%s could not stop the service: %s", manager.managerName(), bounded(output))
	}
	if err := os.Remove(manager.unitPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return serviceResult{}, errors.New("Service stopped but its file could not be removed")
	}
	if output, err := manager.reloadAfterRemove(); err != nil {
		return serviceResult{}, fmt.Errorf("Service removed but daemon-reload failed: %s", bounded(output))
	}
	return serviceResult{summary: "Removed " + manager.unitPath() + " and unloaded " + manager.unitLabel() + "\n", value: map[string]any{"uninstalled": true, "unit": manager.unitPath()}}, nil
}
