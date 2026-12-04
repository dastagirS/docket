package main

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordedCall struct {
	name      string
	arguments []string
}

func newServiceFixture(t *testing.T) (*serviceManager, *[]recordedCall, *int) {
	t.Helper()
	directory := t.TempDir()
	calls := &[]recordedCall{}
	healthCalls := new(int)
	manager := &serviceManager{
		unitDirectory: filepath.Join(directory, "systemd", "user"),
		executable:    "/opt/docket",
		homeDirectory: "/home/tester",
		goos:          "linux",
		lookPath:      func(string) (string, error) { return "/usr/bin/systemctl", nil },
		run: func(name string, arguments ...string) (string, error) {
			*calls = append(*calls, recordedCall{name: name, arguments: arguments})
			return "", nil
		},
		health:    func(string) error { *healthCalls++; return nil },
		healthTry: 2,
		healthGap: time.Millisecond,
	}
	return manager, calls, healthCalls
}

func installFixtureDatabase(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "data", "docket.sqlite")
}

func TestServiceInstallWritesManagedUnit(t *testing.T) {
	manager, calls, healthCalls := newServiceFixture(t)
	database := installFixtureDatabase(t)
	result, err := runServiceAction(manager, "install", []string{"--database", database, "--listen", "127.0.0.1:7331"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(manager.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	unit := string(payload)
	for _, expected := range []string{
		serviceMarker,
		`ExecStart="/opt/docket" serve --database "` + database + `" --listen "127.0.0.1:7331" --public-url "http://127.0.0.1:7331"`,
		"Restart=on-failure",
		"UMask=0077",
		"NoNewPrivileges=yes",
		"WorkingDirectory=" + filepath.Dir(database),
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, expected) {
			t.Fatalf("unit missing %q:\n%s", expected, unit)
		}
	}
	information, err := os.Stat(manager.unitPath())
	if err != nil || information.Mode().Perm() != 0o600 {
		t.Fatalf("unit permissions: %v %v", information.Mode(), err)
	}
	if _, err := os.Stat(filepath.Dir(database)); err != nil {
		t.Fatalf("database directory was not created: %v", err)
	}
	if len(*calls) != 2 || (*calls)[0].name != "systemctl" || strings.Join((*calls)[0].arguments, " ") != "--user daemon-reload" || strings.Join((*calls)[1].arguments, " ") != "--user enable --now docket.service" {
		t.Fatalf("systemctl calls: %+v", *calls)
	}
	if *healthCalls != 1 {
		t.Fatalf("install must confirm health once, got %d", *healthCalls)
	}
	if result.value["public_url"] != "http://127.0.0.1:7331" || result.value["installed"] != true {
		t.Fatalf("result: %+v", result.value)
	}
	if !strings.Contains(result.summary, "Installed ") || !strings.Contains(result.summary, "healthy at") {
		t.Fatalf("summary: %q", result.summary)
	}
}

func TestServiceInstallRefusesForeignUnitAndBacksItUpWithForce(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	if err := os.MkdirAll(manager.unitDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(manager.unitDirectory, "docket.service")
	original := "[Unit]\nDescription=Hand written\n"
	if err := os.WriteFile(foreign, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runServiceAction(manager, "install", []string{"--database", installFixtureDatabase(t)})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("a foreign unit must be refused: %v", err)
	}
	if payload, _ := os.ReadFile(foreign); string(payload) != original {
		t.Fatal("refused install must not touch the existing unit")
	}
	database := installFixtureDatabase(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", database, "--force"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(manager.unitDirectory)
	if err != nil {
		t.Fatal(err)
	}
	backup := ""
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".bak-") {
			backup = entry.Name()
		}
	}
	if backup == "" {
		t.Fatal("--force must back the foreign unit up")
	}
	if payload, _ := os.ReadFile(filepath.Join(manager.unitDirectory, backup)); string(payload) != original {
		t.Fatal("backup must preserve the original bytes")
	}
	if payload, _ := os.ReadFile(foreign); !strings.Contains(string(payload), serviceMarker) {
		t.Fatal("forced install must write the managed unit")
	}
}

func TestServiceInstallValidatesInputs(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	for name, arguments := range map[string][]string{
		"bad listen":            {"--listen", "127.0.0.1"},
		"bad port":              {"--listen", "127.0.0.1:0"},
		"public listen no url":  {"--listen", "0.0.0.0:7331"},
		"credentials":           {"--public-url", "http://user:pass@127.0.0.1:7331"},
		"path in public url":    {"--public-url", "http://127.0.0.1:7331/api"},
		"database is directory": {"--database", t.TempDir()},
	} {
		if _, err := runServiceAction(manager, "install", arguments); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	// A dry run prints the unit and writes nothing.
	result, err := runServiceAction(manager, "install", []string{"--database", installFixtureDatabase(t), "--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if result.value["dry_run"] != true || !strings.Contains(result.summary, serviceMarker) {
		t.Fatalf("dry run: %+v", result.value)
	}
	if _, err := os.Stat(manager.unitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a dry run must not write a unit")
	}
}

func TestServiceCommandsRequireAManagedUnit(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	status, err := runServiceAction(manager, "status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if status.value["installed"] != false {
		t.Fatalf("status without a unit: %+v", status.value)
	}
	for _, action := range []string{"start", "stop", "restart", "logs", "uninstall"} {
		if _, err := runServiceAction(manager, action, nil); err == nil || !strings.Contains(err.Error(), "No Docket service installed") {
			t.Fatalf("%s must refuse without a unit: %v", action, err)
		}
	}
	// An unmanaged unit is refused as well.
	if err := os.MkdirAll(manager.unitDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.unitPath(), []byte("[Unit]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runServiceAction(manager, "restart", nil); err == nil || !strings.Contains(err.Error(), "was not written by docket") {
		t.Fatalf("unmanaged unit must be refused: %v", err)
	}
}

func TestServiceStartRestartHealthAndUninstall(t *testing.T) {
	manager, calls, healthCalls := newServiceFixture(t)
	database := installFixtureDatabase(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", database}); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	*calls = (*calls)[:0]
	result, err := runServiceAction(manager, "restart", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || strings.Join((*calls)[0].arguments, " ") != "--user restart docket.service" {
		t.Fatalf("restart calls: %+v", *calls)
	}
	if !strings.Contains(result.summary, "healthy at http://127.0.0.1:7331") {
		t.Fatalf("restart summary: %q", result.summary)
	}
	if *healthCalls < 2 {
		t.Fatalf("restart must probe health, got %d", *healthCalls)
	}
	// An unhealthy unit surfaces the failure instead of claiming success.
	manager.health = func(string) error { return errors.New("connection refused") }
	if _, err := runServiceAction(manager, "restart", nil); err == nil || !strings.Contains(err.Error(), "not healthy") {
		t.Fatalf("unhealthy restart: %v", err)
	}
	manager.health = func(string) error { return nil }
	*calls = (*calls)[:0]
	if _, err := runServiceAction(manager, "uninstall", nil); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || strings.Join((*calls)[0].arguments, " ") != "--user disable --now docket.service" || strings.Join((*calls)[1].arguments, " ") != "--user daemon-reload" {
		t.Fatalf("uninstall calls: %+v", *calls)
	}
	if _, err := os.Stat(manager.unitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("uninstall must remove the unit")
	}
}

func TestServiceStatusReportsStateAndHealth(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", installFixtureDatabase(t)}); err != nil {
		t.Fatal(err)
	}
	manager.run = func(name string, arguments ...string) (string, error) {
		if name == "systemctl" && len(arguments) > 2 && arguments[1] == "show" {
			return "ActiveState=active\nSubState=running\nMainPID=4242\n", nil
		}
		return "", nil
	}
	result, err := runServiceAction(manager, "status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.value["active"] != true || result.value["pid"] != "4242" || result.value["healthy"] != true {
		t.Fatalf("status value: %+v", result.value)
	}
	if !strings.Contains(result.summary, "active (running), pid 4242") {
		t.Fatalf("status summary: %q", result.summary)
	}
}

func TestServiceLogsBoundsInput(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", installFixtureDatabase(t)}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"0", "5000"} {
		if _, err := runServiceAction(manager, "logs", []string{"--lines", value}); err == nil {
			t.Fatalf("--lines %s must be refused", value)
		}
	}
}

func TestServiceRejectsUnsupportedPlatform(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	manager.goos = "windows"
	if err := manager.supported(); err == nil || !strings.Contains(err.Error(), "Linux and macOS") {
		t.Fatalf("windows must be refused: %v", err)
	}
	manager.goos = "linux"
	manager.lookPath = func(string) (string, error) { return "", errors.New("missing") }
	if err := manager.supported(); err == nil || !strings.Contains(err.Error(), "systemctl") {
		t.Fatalf("missing systemctl must be refused: %v", err)
	}
	manager.goos = "darwin"
	if err := manager.supported(); err == nil || !strings.Contains(err.Error(), "launchctl") {
		t.Fatalf("missing launchctl must be refused: %v", err)
	}
}

func TestServiceOriginDefaults(t *testing.T) {
	for name, scenario := range map[string]struct{ listen, public, expected string }{
		"loopback default": {"127.0.0.1:7331", "", "http://127.0.0.1:7331"},
		"localhost":        {"localhost:7331", "", "http://localhost:7331"},
		"wildcard bind":    {"0.0.0.0:7331", "http://board.lan:7331", "http://board.lan:7331"},
	} {
		origin, err := serviceOrigin(scenario.listen, scenario.public)
		if err != nil || origin != scenario.expected {
			t.Fatalf("%s: %q %v", name, origin, err)
		}
	}
}

func TestServiceUnitEscapingFollowsSystemdRules(t *testing.T) {
	manager, _, _ := newServiceFixture(t)
	// WorkingDirectory takes a bare path: quotes would become part of it, and % is a specifier.
	unit := serviceUnit(manager, "/srv/my board%/docket.sqlite", "127.0.0.1:7331", "http://127.0.0.1:7331")
	if !strings.Contains(unit, "WorkingDirectory=/srv/my\\x20board%%\n") {
		t.Fatalf("unquoted escaped path missing:\n%s", unit)
	}
	if strings.Contains(unit, "WorkingDirectory=\"") {
		t.Fatal("WorkingDirectory must not be quoted")
	}
	// ExecStart is a shell-like word list, so its arguments are quoted and percent-escaped.
	if !strings.Contains(unit, `--database "/srv/my board%%/docket.sqlite"`) {
		t.Fatalf("ExecStart argument must stay one quoted word:\n%s", unit)
	}
}

func TestServiceInstallRollsBackARefusedUnit(t *testing.T) {
	manager, calls, _ := newServiceFixture(t)
	failEnable := true
	manager.run = func(name string, arguments ...string) (string, error) {
		*calls = append(*calls, recordedCall{name: name, arguments: arguments})
		if failEnable && name == "systemctl" && len(arguments) > 2 && arguments[2] == "--now" {
			return "Unit docket.service has a bad unit file setting.", errors.New("exit 1")
		}
		return "", nil
	}
	_, err := runServiceAction(manager, "install", []string{"--database", installFixtureDatabase(t)})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("a refused unit must be reported and rolled back: %v", err)
	}
	if _, err := os.Stat(manager.unitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused unit must be removed, not left enabled")
	}
	disableSeen := false
	for _, call := range *calls {
		if len(call.arguments) > 1 && call.arguments[1] == "disable" {
			disableSeen = true
		}
	}
	if !disableSeen {
		t.Fatalf("rollback must disable the refused unit: %+v", *calls)
	}
}

func newDarwinServiceFixture(t *testing.T) (*serviceManager, *[]recordedCall, *int) {
	t.Helper()
	home := t.TempDir()
	calls := &[]recordedCall{}
	healthCalls := new(int)
	return &serviceManager{
		unitDirectory: filepath.Join(home, "Library", "LaunchAgents"),
		logPath:       filepath.Join(home, "Library", "Logs", "docket.log"),
		executable:    "/Applications/docket",
		homeDirectory: home,
		goos:          "darwin",
		uid:           501,
		lookPath:      func(string) (string, error) { return "/bin/launchctl", nil },
		run: func(name string, arguments ...string) (string, error) {
			*calls = append(*calls, recordedCall{name: name, arguments: arguments})
			return "", nil
		},
		health:    func(string) error { *healthCalls++; return nil },
		healthTry: 2,
		healthGap: time.Millisecond,
	}, calls, healthCalls
}

func TestServiceLaunchdInstallWritesPlist(t *testing.T) {
	manager, calls, healthCalls := newDarwinServiceFixture(t)
	database := filepath.Join(manager.homeDirectory, "data", "docket.sqlite")
	result, err := runServiceAction(manager, "install", []string{"--database", database})
	if err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(manager.homeDirectory, "Library", "LaunchAgents", "dev.docket.board.plist")
	payload, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatal(err)
	}
	plist := string(payload)
	for _, expected := range []string{
		launchdMarker,
		"<key>Label</key>\n\t<string>dev.docket.board</string>",
		"<string>/Applications/docket</string>\n\t\t<string>serve</string>",
		"<string>--public-url</string>\n\t\t<string>http://127.0.0.1:7331</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>SuccessfulExit</key>\n\t\t<false/>",
		"<key>Umask</key>\n\t<integer>63</integer>",
		"<key>StandardOutPath</key>\n\t<string>" + manager.logPath + "</string>",
		"<key>WorkingDirectory</key>\n\t<string>" + filepath.Dir(database) + "</string>",
	} {
		if !strings.Contains(plist, expected) {
			t.Fatalf("plist missing %q:\n%s", expected, plist)
		}
	}
	decoder := xml.NewDecoder(strings.NewReader(plist))
	for {
		if _, err := decoder.Token(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("plist is not well-formed XML: %v", err)
			}
			break
		}
	}
	information, err := os.Stat(plistPath)
	if err != nil || information.Mode().Perm() != 0o600 {
		t.Fatalf("plist permissions: %v %v", information.Mode(), err)
	}
	if _, err := os.Stat(filepath.Dir(manager.logPath)); err != nil {
		t.Fatalf("log directory was not created: %v", err)
	}
	if len(*calls) != 2 || strings.Join((*calls)[0].arguments, " ") != "bootout gui/501/dev.docket.board" || strings.Join((*calls)[1].arguments, " ") != "bootstrap gui/501 "+plistPath {
		t.Fatalf("launchctl calls: %+v", *calls)
	}
	if *healthCalls != 1 {
		t.Fatalf("install must confirm health once, got %d", *healthCalls)
	}
	if result.value["platform"] != "darwin" || result.value["unit"] != plistPath {
		t.Fatalf("result: %+v", result.value)
	}
}

func TestServiceLaunchdStatusLogsAndVerbs(t *testing.T) {
	manager, calls, _ := newDarwinServiceFixture(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", filepath.Join(manager.homeDirectory, "data", "docket.sqlite")}); err != nil {
		t.Fatal(err)
	}
	*calls = (*calls)[:0]
	manager.run = func(name string, arguments ...string) (string, error) {
		*calls = append(*calls, recordedCall{name: name, arguments: arguments})
		if len(arguments) > 0 && arguments[0] == "print" {
			return "gui/501/dev.docket.board = {\n\tstate = running\n\tpid = 4242\n}\n", nil
		}
		return "", nil
	}
	status, err := runServiceAction(manager, "status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if status.value["active"] != true || status.value["pid"] != "4242" || status.value["healthy"] != true {
		t.Fatalf("status: %+v", status.value)
	}
	*calls = (*calls)[:0]
	for action, expected := range map[string]string{
		"start":   "bootstrap gui/501 " + manager.unitPath(),
		"stop":    "bootout gui/501/dev.docket.board",
		"restart": "kickstart -k gui/501/dev.docket.board",
	} {
		if _, err := runServiceAction(manager, action, nil); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if got := strings.Join((*calls)[len(*calls)-1].arguments, " "); got != expected {
			t.Fatalf("%s ran %q, want %q", action, got, expected)
		}
	}
	if err := os.MkdirAll(filepath.Dir(manager.logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.logPath, []byte("first\nsecond\nthird\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := runServiceAction(manager, "logs", []string{"--lines", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if logs.value["log"] != "second\nthird" {
		t.Fatalf("logs: %q", logs.value["log"])
	}
	*calls = (*calls)[:0]
	if _, err := runServiceAction(manager, "uninstall", nil); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || strings.Join((*calls)[0].arguments, " ") != "bootout gui/501/dev.docket.board" {
		t.Fatalf("uninstall calls: %+v", *calls)
	}
	if _, err := os.Stat(manager.unitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("uninstall must remove the plist")
	}
}

func TestServiceLaunchdNotLoadedStatusIsAState(t *testing.T) {
	manager, _, _ := newDarwinServiceFixture(t)
	if _, err := runServiceAction(manager, "install", []string{"--database", filepath.Join(manager.homeDirectory, "data", "docket.sqlite")}); err != nil {
		t.Fatal(err)
	}
	manager.run = func(name string, arguments ...string) (string, error) {
		return "Could not find service \"dev.docket.board\" in domain for user gui: 501", errors.New("exit 113")
	}
	status, err := runServiceAction(manager, "status", nil)
	if err != nil {
		t.Fatalf("an unloaded agent must report state, not fail: %v", err)
	}
	if status.value["active"] != false || status.value["sub_state"] != "not loaded" {
		t.Fatalf("status: %+v", status.value)
	}
}

func TestServiceLaunchdRefusesForeignPlistAndEscapesXML(t *testing.T) {
	manager, _, _ := newDarwinServiceFixture(t)
	if err := os.MkdirAll(manager.unitDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.unitPath(), []byte("<plist>hand written</plist>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runServiceAction(manager, "install", []string{"--database", filepath.Join(manager.homeDirectory, "data", "docket.sqlite")}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("a foreign plist must be refused: %v", err)
	}
	database := filepath.Join(manager.homeDirectory, "a & b", "docket.sqlite")
	if _, err := runServiceAction(manager, "install", []string{"--database", database, "--force"}); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(manager.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "a &amp; b") {
		t.Fatalf("paths must be XML-escaped:\n%s", payload)
	}
}
