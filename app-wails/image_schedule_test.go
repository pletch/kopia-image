package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func validScheduleSettings() *imageScheduleSettings {
	return &imageScheduleSettings{
		Volumes:  []string{"C:", "D:"},
		At:       "02:30",
		Days:     []string{"Monday", "Thursday"},
		CheckDay: "Sunday",
		CheckAt:  "12:00",
		Wake:     true,
	}
}

func TestImageScheduleSettings_installArgs(t *testing.T) {
	args, err := validScheduleSettings().installArgs(`C:\cfg\repository.config`, "id1")
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"--config-file", `C:\cfg\repository.config`, "image", "schedule", "install", "C:", "D:",
		"--at", "02:30", "--check-day", "Sunday", "--check-at", "12:00", "--days", "Monday,Thursday",
		"--wake", "--no-allow-on-battery", "--request-id", "id1",
	}

	if !slices.Equal(args, want) {
		t.Fatalf("got %q\nwant %q", args, want)
	}

	// every day, no weekly check
	s := validScheduleSettings()
	s.Days = nil
	s.CheckDay = "none"

	args, err = s.installArgs("cfg", "id2")
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(args, "--days") || !slices.Contains(args, "none") {
		t.Fatalf("got %q", args)
	}
}

// TestImageScheduleSettings_rejects checks the values that must never reach
// a command line run as administrator.
func TestImageScheduleSettings_rejects(t *testing.T) {
	cases := map[string]func(s *imageScheduleSettings){
		"no volumes":               func(s *imageScheduleSettings) { s.Volumes = nil },
		"a path as a volume":       func(s *imageScheduleSettings) { s.Volumes = []string{`C:\Windows`} },
		"a flag as a volume":       func(s *imageScheduleSettings) { s.Volumes = []string{"--kopia-exe=evil.exe"} },
		"a lower-case letter":      func(s *imageScheduleSettings) { s.Volumes = []string{"c:"} },
		"the same volume twice":    func(s *imageScheduleSettings) { s.Volumes = []string{"C:", "C:"} },
		"a bad time":               func(s *imageScheduleSettings) { s.At = "25:00" },
		"a time with a flag":       func(s *imageScheduleSettings) { s.At = "02:00 --kopia-exe=x" },
		"a bad check time":         func(s *imageScheduleSettings) { s.CheckAt = "noon" },
		"an unknown day":           func(s *imageScheduleSettings) { s.Days = []string{"Funday"} },
		"a day list in one string": func(s *imageScheduleSettings) { s.Days = []string{"Monday,Tuesday"} },
		"the same day twice":       func(s *imageScheduleSettings) { s.Days = []string{"Monday", "Monday"} },
		"an unknown check day":     func(s *imageScheduleSettings) { s.CheckDay = "--check-ntfs" },
	}

	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s := validScheduleSettings()
			change(s)

			if args, err := s.installArgs("cfg", "id"); !errors.Is(err, errInvalidSchedule) {
				t.Fatalf("accepted: %q", args)
			}
		})
	}
}

// fakeKopia stands in for kopia run as administrator: it records an outcome
// under the request ID it was given, as kopia does.
func fakeKopia(t *testing.T, dir string, outcome func(args []string) imageScheduleOutcome, ran *[][]string) elevatedRunner {
	t.Helper()

	return func(_ string, args []string, _ string, _ time.Duration) (uint32, error) {
		*ran = append(*ran, args)

		o := outcome(args)
		o.ID = args[slices.Index(args, "--request-id")+1]

		b, err := json.Marshal(o)
		if err != nil {
			return 0, err
		}

		if err := os.WriteFile(filepath.Join(dir, imageScheduleRequestFile), b, 0o600); err != nil {
			return 0, err
		}

		if !o.Success {
			return 1, nil
		}

		return 0, nil
	}
}

// testRepoPassword is what scheduleShell's readPassword returns.
const testRepoPassword = "repo password"

func scheduleShell(t *testing.T) *shell {
	t.Helper()

	sh := &shell{servers: map[string]*repoServer{}, configs: &configStore{dir: t.TempDir()}, imageStateDir: t.TempDir()}
	sh.servers[defaultRepoID] = newRepoServer(defaultRepoID, sh)
	sh.readPassword = func(configFile string) (string, error) {
		if configFile != sh.configs.configFile(defaultRepoID) {
			return "", fmt.Errorf("password of %v", configFile)
		}

		return testRepoPassword, nil
	}

	return sh
}

func TestInstallImageSchedule(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, &ran)

	if err := sh.installImageSchedule(defaultRepoID, validScheduleSettings()); err != nil {
		t.Fatal(err)
	}

	// the window's own repository connection
	if len(ran) != 1 || ran[0][1] != sh.configs.configFile(defaultRepoID) {
		t.Fatalf("ran %q", ran)
	}

	// kopia's reason for a failure reaches the page
	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Error: "unable to get the repository password"}
	}, &ran)

	err := sh.installImageSchedule(defaultRepoID, validScheduleSettings())
	if err == nil || !strings.Contains(err.Error(), "unable to get the repository password") {
		t.Fatalf("got %v", err)
	}

	// an outcome of another request does not count
	sh.runElevated = func(string, []string, string, time.Duration) (uint32, error) { return 2, nil }

	err = sh.installImageSchedule(defaultRepoID, validScheduleSettings())
	if err == nil || !strings.Contains(err.Error(), "exit code 2") {
		t.Fatalf("got %v", err)
	}

	// a declined prompt
	sh.runElevated = func(string, []string, string, time.Duration) (uint32, error) { return 0, errElevationCanceled }

	if err := sh.installImageSchedule(defaultRepoID, validScheduleSettings()); !errors.Is(err, errElevationCanceled) {
		t.Fatalf("got %v", err)
	}

	// another window's repository is not this window's to schedule
	if err := sh.installImageSchedule("other", validScheduleSettings()); err == nil {
		t.Fatal("installed for an unknown repository")
	}
}

func TestRemoveImageSchedule(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, &ran)

	if err := sh.removeImageSchedule(); err != nil {
		t.Fatal(err)
	}

	if len(ran) != 1 || !slices.Equal(ran[0][:3], []string{"image", "schedule", "remove"}) {
		t.Fatalf("ran %q", ran)
	}
}

func TestServeShim_imageSchedule(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, &ran)

	post := func(action, contentType, site, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, shimPrefix+action, strings.NewReader(body))
		r.Header.Set(windowNameHeader, windowName(defaultRepoID))
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Sec-Fetch-Site", site)

		rec := httptest.NewRecorder()
		(&proxyHandler{host: sh}).ServeHTTP(rec, r)

		return rec
	}

	body, err := json.Marshal(validScheduleSettings())
	if err != nil {
		t.Fatal(err)
	}

	if rec := post("install-image-schedule", "application/json", "same-origin", string(body)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"done"`) {
		t.Fatalf("install: got %v: %s", rec.Code, rec.Body)
	}

	if rec := post("remove-image-schedule", "application/json", "same-origin", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("remove: got %v: %s", rec.Code, rec.Body)
	}

	// invalid settings are refused before any prompt
	if rec := post("install-image-schedule", "application/json", "same-origin", `{"volumes":["C:\\Windows"],"at":"02:00","checkDay":"none","checkAt":"12:00"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings: got %v: %s", rec.Code, rec.Body)
	}

	// other sites and forms cannot act
	if rec := post("install-image-schedule", "application/json", "cross-site", string(body)); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: got %v", rec.Code)
	}

	if rec := post("remove-image-schedule", "application/x-www-form-urlencoded", "", `{}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form: got %v", rec.Code)
	}

	if len(ran) != 2 {
		t.Fatalf("ran %v times, want 2", len(ran))
	}
}

func TestServeShim_createImageAndRecoveryMedia(t *testing.T) {
	sh := scheduleShell(t)

	var consoles, detached [][]string

	sh.runConsole = func(exe string, args []string) error {
		consoles = append(consoles, append([]string{exe}, args...))
		return nil
	}

	sh.runDetached = func(exe string, args []string, _ string) error {
		detached = append(detached, append([]string{exe}, args...))
		return nil
	}

	post := func(action, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, shimPrefix+action, strings.NewReader(body))
		r.Header.Set(windowNameHeader, windowName(defaultRepoID))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Sec-Fetch-Site", "same-origin")

		rec := httptest.NewRecorder()
		(&proxyHandler{host: sh}).ServeHTTP(rec, r)

		return rec
	}

	if rec := post("create-image", `{"volumes":["C:","D:"]}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"started"`) {
		t.Fatalf("create-image: got %v: %s", rec.Code, rec.Body)
	}

	cfg := sh.configs.configFile(defaultRepoID)

	// an image runs without a window, with a request ID for its outcome
	got := detached[0]
	if want := []string{sh.kopiaPath, "--config-file", cfg, "image", "create", "C:", "D:", "--request-id"}; len(got) != len(want)+1 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("ran %q, want %q and an ID", got, want)
	}

	if rec := post("create-recovery-media", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("create-recovery-media: got %v: %s", rec.Code, rec.Body)
	}

	// recovery media asks which USB disk to erase in its console
	if want := []string{sh.kopiaPath, "--config-file", cfg, "image", "recovery-media", "create"}; len(consoles) != 1 || !slices.Equal(consoles[0], want) {
		t.Fatalf("ran %q, want %q", consoles, want)
	}

	// with the drivers of other computers
	if rec := post("create-recovery-media", `{"driverHosts":["LAPTOP","nas.home"]}`); rec.Code != http.StatusOK {
		t.Fatalf("create-recovery-media with drivers: got %v: %s", rec.Code, rec.Body)
	}

	if want := []string{sh.kopiaPath, "--config-file", cfg, "image", "recovery-media", "create", "--drivers-from", "LAPTOP", "--drivers-from", "nas.home"}; len(consoles) != 2 || !slices.Equal(consoles[1], want) {
		t.Fatalf("ran %q, want %q", consoles, want)
	}

	// the drivers of every computer, saved as an ISO file named in a dialog
	iso := filepath.Join(t.TempDir(), "media.iso")
	sh.saveISO = func(name string) (string, error) {
		if !strings.HasPrefix(name, "kopia-recovery-") || !strings.HasSuffix(name, ".iso") {
			t.Errorf("suggested name %q", name)
		}

		return iso, nil
	}

	if rec := post("create-recovery-media", `{"driverHosts":["LAPTOP"],"allDrivers":true,"iso":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"started"`) {
		t.Fatalf("create-recovery-media as ISO: got %v: %s", rec.Code, rec.Body)
	}

	if want := []string{sh.kopiaPath, "--config-file", cfg, "image", "recovery-media", "create", "--drivers-from", "all", "--iso", iso}; len(consoles) != 3 || !slices.Equal(consoles[2], want) {
		t.Fatalf("ran %q, want %q", consoles, want)
	}

	// a canceled save dialog runs nothing
	sh.saveISO = func(string) (string, error) { return "", nil }

	if rec := post("create-recovery-media", `{"iso":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"canceled"`) {
		t.Fatalf("canceled save dialog: got %v: %s", rec.Code, rec.Body)
	}

	// an ISO path reaches the administrator command line only as such
	existing := filepath.Join(t.TempDir(), "old.iso")
	if err := os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"media.iso", `-x.iso`, `C:\media.img`, `C:\a"b.iso`, existing} {
		sh.saveISO = func(string) (string, error) { return p, nil }

		if rec := post("create-recovery-media", `{"iso":true}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid recovery media options") {
			t.Fatalf("%v: got %v: %s", p, rec.Code, rec.Body)
		}
	}

	if len(consoles) != 3 {
		t.Fatalf("invalid ISO paths ran %q", consoles[3:])
	}

	consoles = consoles[:2]

	// computer names reach the administrator command line only as such
	for _, body := range []string{
		`{"driverHosts":["--config-file=x"]}`, `{"driverHosts":["-x"]}`, `{"driverHosts":["a b"]}`,
		`{"driverHosts":["C:\\x"]}`, `{"driverHosts":["all"]}`, `{"driverHosts":["pc","PC"]}`, `{"driverHosts":[""]}`,
	} {
		if rec := post("create-recovery-media", body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid recovery media options") {
			t.Fatalf("%v: got %v: %s", body, rec.Code, rec.Body)
		}
	}

	if len(consoles) != 2 {
		t.Fatalf("invalid requests ran %q", consoles[2:])
	}

	// what reaches the administrator command line is checked
	for _, body := range []string{`{"volumes":[]}`, `{"volumes":["C:\\Windows"]}`, `{"volumes":["--config-file=x"]}`} {
		if rec := post("create-image", body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid image schedule") {
			t.Fatalf("%v: got %v: %s", body, rec.Code, rec.Body)
		}
	}

	// a declined prompt
	sh.runDetached = func(string, []string, string) error { return errElevationCanceled }

	if rec := post("create-image", `{"volumes":["C:"]}`); !strings.Contains(rec.Body.String(), `"canceled"`) {
		t.Fatalf("declined: got %v: %s", rec.Code, rec.Body)
	}

	if len(detached) != 1 {
		t.Fatalf("started %v images, want 1", len(detached))
	}
}

func TestStopImage(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Error: "no image is being created"}
	}, &ran)

	err := sh.stopImage()
	if err == nil || !strings.Contains(err.Error(), "no image is being created") {
		t.Fatalf("got %v", err)
	}

	if len(ran) != 1 || !slices.Equal(ran[0][:2], []string{"image", "stop"}) {
		t.Fatalf("ran %q", ran)
	}
}

func TestUpdateImageSchedule(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, &ran)

	if err := sh.updateImageSchedule(); err != nil {
		t.Fatal(err)
	}

	if len(ran) != 1 || !slices.Equal(ran[0][:3], []string{"image", "schedule", "update"}) {
		t.Fatalf("ran %q", ran)
	}

	// kopia's reason reaches the page
	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Error: "the scheduled tasks' repository connection is missing"}
	}, &ran)

	if err := sh.updateImageSchedule(); err == nil || !strings.Contains(err.Error(), "connection is missing") {
		t.Fatalf("got %v", err)
	}
}

func TestPauseImageSchedule(t *testing.T) {
	sh := scheduleShell(t)

	var ran [][]string

	sh.runElevated = fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, &ran)

	if err := sh.pauseImageSchedule(false); err != nil {
		t.Fatal(err)
	}

	if err := sh.pauseImageSchedule(true); err != nil {
		t.Fatal(err)
	}

	if len(ran) != 2 || !slices.Equal(ran[0][:3], []string{"image", "schedule", "pause"}) || !slices.Equal(ran[1][:3], []string{"image", "schedule", "resume"}) {
		t.Fatalf("ran %q", ran)
	}
}

func TestImageScheduleSettings_diskSchedules(t *testing.T) {
	s := validScheduleSettings()
	s.Volumes = []string{"C:"}
	s.Disks = []imageDiskSchedule{
		{Volumes: []string{"D:", "E:"}, At: "21:30", Days: []string{"Monday", "Thursday"}},
		{Volumes: []string{"F:"}, At: "03:00"},
	}

	args, err := s.installArgs("cfg", "id1")
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"--config-file", "cfg", "image", "schedule", "install", "C:",
		"--at", "02:30", "--check-day", "Sunday", "--check-at", "12:00", "--days", "Monday,Thursday",
		"--disk-schedule", "D:,E:=21:30/Monday,Thursday", "--disk-schedule", "F:=03:00",
		"--wake", "--no-allow-on-battery", "--request-id", "id1",
	}

	if !slices.Equal(args, want) {
		t.Fatalf("got %q\nwant %q", args, want)
	}

	// only schedules of their own
	s.Volumes = nil

	if _, err := s.installArgs("cfg", "id2"); err != nil {
		t.Fatal(err)
	}

	for name, bad := range map[string]func(*imageScheduleSettings){
		"volume in two schedules": func(s *imageScheduleSettings) { s.Disks[1].Volumes = []string{"D:"} },
		"volume also in Volumes":  func(s *imageScheduleSettings) { s.Volumes = []string{"F:"} },
		"empty schedule":          func(s *imageScheduleSettings) { s.Disks[1].Volumes = nil },
		"bad volume":              func(s *imageScheduleSettings) { s.Disks[0].Volumes = []string{"D:=01:00 --x"} },
		"bad time":                func(s *imageScheduleSettings) { s.Disks[0].At = "21:30/Sunday" },
		"bad day":                 func(s *imageScheduleSettings) { s.Disks[0].Days = []string{"Sunday,Monday"} },
		"repeated day":            func(s *imageScheduleSettings) { s.Disks[0].Days = []string{"Sunday", "Sunday"} },
		"no volumes at all":       func(s *imageScheduleSettings) { s.Disks = nil },
		"too many schedules": func(s *imageScheduleSettings) {
			s.Disks = make([]imageDiskSchedule, maxImageDiskSchedules+1)
		},
	} {
		s := validScheduleSettings()
		s.Volumes = nil
		s.Disks = []imageDiskSchedule{
			{Volumes: []string{"D:", "E:"}, At: "21:30", Days: []string{"Monday"}},
			{Volumes: []string{"F:"}, At: "03:00"},
		}

		bad(s)

		if _, err := s.installArgs("cfg", "id"); !errors.Is(err, errInvalidSchedule) {
			t.Errorf("%v: got %v, want an invalid schedule", name, err)
		}
	}
}

// TestRepositoryPasswordGoesToElevatedKopia checks that the commands that open
// the repository get its password through the runner, for when another
// account approves the prompt, and that the others get none.
func TestRepositoryPasswordGoesToElevatedKopia(t *testing.T) {
	sh := scheduleShell(t)

	var secrets []string

	ran := fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, new([][]string))

	sh.runElevated = func(exe string, args []string, secret string, timeout time.Duration) (uint32, error) {
		secrets = append(secrets, secret)
		return ran(exe, args, secret, timeout)
	}

	sh.runDetached = func(_ string, _ []string, secret string) error {
		secrets = append(secrets, secret)
		return nil
	}

	if err := sh.installImageSchedule(defaultRepoID, validScheduleSettings()); err != nil {
		t.Fatal(err)
	}

	if err := sh.startImage(defaultRepoID, []string{"C:"}); err != nil {
		t.Fatal(err)
	}

	if err := sh.removeImageSchedule(); err != nil {
		t.Fatal(err)
	}

	if want := []string{testRepoPassword, testRepoPassword, ""}; !slices.Equal(secrets, want) {
		t.Fatalf("secrets %q, want %q", secrets, want)
	}
}

// TestUnreadablePasswordStopsBeforePrompt checks that no administrator prompt
// opens when the password cannot be handed over.
func TestUnreadablePasswordStopsBeforePrompt(t *testing.T) {
	sh := scheduleShell(t)
	sh.readPassword = func(string) (string, error) { return "", errors.New("not saved") }
	sh.runElevated = refuseElevation
	sh.runDetached = func(string, []string, string) error {
		t.Fatal("prompted")
		return nil
	}

	if err := sh.installImageSchedule(defaultRepoID, validScheduleSettings()); err == nil || !strings.Contains(err.Error(), "not saved") {
		t.Fatalf("install: %v", err)
	}

	if err := sh.startImage(defaultRepoID, []string{"C:"}); err == nil {
		t.Fatal("create image did not fail")
	}
}

// TestServeShim_elevationStage checks that the page can tell an open
// administrator prompt from kopia running after it, and from neither.
func TestServeShim_elevationStage(t *testing.T) {
	sh := scheduleShell(t)

	stage := func() string {
		r := httptest.NewRequest(http.MethodPost, shimPrefix+"elevation-status", strings.NewReader("{}"))
		r.Header.Set(windowNameHeader, windowName(defaultRepoID))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Sec-Fetch-Site", "same-origin")

		rec := httptest.NewRecorder()
		(&proxyHandler{host: sh}).ServeHTTP(rec, r)

		var v struct{ Stage string }
		if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
			t.Fatalf("%v: %v", rec.Code, err)
		}

		return v.Stage
	}

	if got := stage(); got != stageNone {
		t.Fatalf("before: %q", got)
	}

	var during string

	ran := fakeKopia(t, sh.imageStateDir, func([]string) imageScheduleOutcome {
		return imageScheduleOutcome{Success: true}
	}, new([][]string))

	sh.runElevated = func(exe string, args []string, secret string, timeout time.Duration) (uint32, error) {
		during = stage()
		return ran(exe, args, secret, timeout)
	}

	if err := sh.installImageSchedule(defaultRepoID, validScheduleSettings()); err != nil {
		t.Fatal(err)
	}

	if during != stagePrompt {
		t.Fatalf("during: %q", during)
	}

	if got := stage(); got != stageNone {
		t.Fatalf("after: %q", got)
	}
}
