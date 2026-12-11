package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/internal/vhdxtest"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot/image/disksource"
	"github.com/kopia/kopia/snapshot/image/schedule"
	"github.com/kopia/kopia/snapshot/image/securedir"
	"github.com/kopia/kopia/tests/testenv"
)

const testTaskFolder = `\KopiaTest`

// buildKopia builds the kopia executable for scheduled tasks to run.
func buildKopia(t *testing.T) string {
	t.Helper()

	exe := filepath.Join(t.TempDir(), "kopia.exe")

	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", exe, "github.com/kopia/kopia").CombinedOutput()
	require.NoError(t, err, "go build:\n%s", out)

	return exe
}

func TestImageScheduleRunsAsSystem(t *testing.T) {
	mnt := vhdxtest.New(t).FormatAndMount()
	require.NoError(t, os.WriteFile(filepath.Join(mnt, "hello.txt"), []byte("hello"), 0o600))

	exe := buildKopia(t)

	env := testenv.NewCLITest(t, testenv.RepoFormatNotImportant, testenv.NewInProcRunner(t))
	env.RunAndExpectSuccess(t, "repo", "create", "filesystem", "--path", env.RepoDir)

	configDir := filepath.Join(t.TempDir(), "image")
	statePath := filepath.Join(t.TempDir(), "state.json")
	loc := []string{"--task-folder", testTaskFolder, "--config-dir", configDir, "--state-file", statePath}

	t.Cleanup(func() {
		for _, name := range []string{"Image create", "Image check"} {
			_ = schedule.Delete(context.Background(), testTaskFolder+`\`+name)
		}
	})

	out := env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "install", mnt, "--at", "03:17", "--days", "mon,thu", "--check-day", "sat", "--kopia-exe", exe, "--request-id", "install-1"}, loc...)...)
	t.Logf("install:\n%s", strings.Join(out, "\n"))

	// the settings and the outcome are recorded where the web UI can read them
	stateDir := filepath.Dir(statePath)

	settings, err := schedule.ReadSettings(schedule.SettingsPath(stateDir))
	require.NoError(t, err)
	require.Equal(t, []string{mnt}, settings.Volumes)
	require.Equal(t, "03:17", settings.At)
	require.Equal(t, []string{"Monday", "Thursday"}, settings.Days)
	require.Equal(t, "Saturday", settings.CheckDay)
	require.NotEmpty(t, settings.ConnectionDigest)

	req, err := schedule.ReadRequest(schedule.RequestPath(stateDir))
	require.NoError(t, err)
	require.Equal(t, "install-1", req.ID)
	require.True(t, req.Success, req.Error)

	// the copied connection and password are readable only by SYSTEM and Administrators
	require.FileExists(t, filepath.Join(configDir, "repository.config"))
	require.FileExists(t, filepath.Join(configDir, "repository.config.kopia-password"))

	// the tasks run a copy of kopia that only administrators can replace, and
	// the password file is encrypted for this computer
	require.FileExists(t, filepath.Join(configDir, "bin", "kopia.exe"))

	passwordFile, err := os.ReadFile(filepath.Join(configDir, "repository.config.kopia-password"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(passwordFile), "dpapi:"), "the password is not stored in the clear")

	dacl, err := securedir.Describe(configDir)
	require.NoError(t, err)
	t.Logf("config folder permissions: %v", dacl)
	require.Contains(t, dacl, "O:BA", "owned by Administrators")
	require.Contains(t, dacl, "D:P")
	require.Contains(t, dacl, "(A;OICI;FA;;;SY)")
	require.Contains(t, dacl, "(A;OICI;FA;;;BA)")
	require.NotContains(t, dacl, ";;;BU)", "no access for ordinary users")

	props, err := schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.NoError(t, err)
	require.Contains(t, props["Next Run Time"], "3:17")
	require.Equal(t, "SYSTEM", props["Run As User"])
	require.Equal(t, "03:17", scheduleRecord(t, env).Disks[0].At)

	// a task changed in Task Scheduler: show warns, and the record has the
	// time Task Scheduler runs it at, which the repository server goes by
	chg, err := exec.CommandContext(t.Context(), "schtasks", "/Change", "/TN", testTaskFolder+`\Image create`, "/ST", "04:45").CombinedOutput()
	require.NoError(t, err, "schtasks /Change:\n%s", chg)

	out, stderr := env.RunAndExpectSuccessWithErrOut(t, append([]string{"image", "schedule", "show"}, loc...)...)
	require.Contains(t, strings.Join(out, "\n"), "Saved schedule: "+mnt+" on Monday, Thursday at 03:17 (Image create)")
	require.Contains(t, strings.Join(stderr, "\n"), `Warning: Task Scheduler runs \KopiaTest\Image create on Monday, Thursday at 04:45, not on Monday, Thursday at 03:17`)

	// pause and resume keep the settings and tell the web UI
	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "pause"}, loc...)...)

	rec := scheduleRecord(t, env)
	require.Equal(t, "04:45", rec.Disks[0].At)
	require.Equal(t, []string{"Monday", "Thursday"}, rec.Disks[0].Days)
	require.True(t, rec.Paused)

	props, err = schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.NoError(t, err)
	require.Equal(t, "Disabled", props["Scheduled Task State"])

	settings, err = schedule.ReadSettings(schedule.SettingsPath(stateDir))
	require.NoError(t, err)
	require.True(t, settings.Paused)
	require.Equal(t, "03:17", settings.At)

	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "resume"}, loc...)...)

	props, err = schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.NoError(t, err)
	require.Equal(t, "Enabled", props["Scheduled Task State"])

	settings, err = schedule.ReadSettings(schedule.SettingsPath(stateDir))
	require.NoError(t, err)
	require.False(t, settings.Paused)

	// run the task now: Task Scheduler runs kopia as SYSTEM
	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "run"}, loc...)...)

	statusPath := disksource.StatusPath(statePath)

	var st *disksource.RunStatus

	require.Eventually(t, func() bool {
		st, err = disksource.ReadRunStatus(statusPath)
		return err == nil
	}, 5*time.Minute, 2*time.Second, "the scheduled run did not finish; logs are in %v", filepath.Join(configDir, "logs"))

	if !st.Success {
		dumpLogs(t, filepath.Join(configDir, "logs"))
	}

	require.True(t, st.Success, "scheduled run failed: %v", st.Error)
	require.Len(t, st.Images, 1)

	// the image belongs to the same user@host as the interactive connection
	out = env.RunAndExpectSuccess(t, "image", "list")
	require.Len(t, out, 2)
	require.Contains(t, out[1], st.Images[0].SnapshotID)

	out = env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "show"}, loc...)...)
	t.Logf("show:\n%s", strings.Join(out, "\n"))
	require.Contains(t, strings.Join(out, "\n"), "succeeded")

	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "remove", "--request-id", "remove-1"}, loc...)...)
	require.NoDirExists(t, configDir)
	require.NoFileExists(t, schedule.SettingsPath(stateDir))

	req, err = schedule.ReadRequest(schedule.RequestPath(stateDir))
	require.NoError(t, err)
	require.Equal(t, "remove-1", req.ID)
	require.True(t, req.Success, req.Error)

	_, err = schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.ErrorIs(t, err, schedule.ErrTaskNotFound)
}

// scheduleRecord returns the only image schedule record of the repository.
func scheduleRecord(t *testing.T, env *testenv.CLITest) *schedule.Record {
	t.Helper()

	var entries []manifest.EntryMetadata

	testutil.MustParseJSONLines(t, env.RunAndExpectSuccess(t, "manifest", "list", "--filter=type:"+schedule.RecordManifestType, "--json"), &entries)
	require.Len(t, entries, 1)

	// "manifest show" heads the payload with comment lines
	var payload []string

	for _, l := range env.RunAndExpectSuccess(t, "manifest", "show", string(entries[0].ID)) {
		if !strings.HasPrefix(strings.TrimSpace(l), "//") {
			payload = append(payload, l)
		}
	}

	var r schedule.Record

	require.NoError(t, json.Unmarshal([]byte(strings.Join(payload, "\n")), &r))

	return &r
}

func dumpLogs(t *testing.T, dir string) {
	t.Helper()

	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			if b, rerr := os.ReadFile(p); rerr == nil {
				t.Logf("%v:\n%s", p, b)
			}
		}

		return nil
	})
}

// TestImageScheduleDiskSchedules checks that disks on schedules of their own
// get a task each, that starting them together images both disks, one after
// the other, and that installing again without a schedule removes its task.
func TestImageScheduleDiskSchedules(t *testing.T) {
	first := vhdxtest.New(t).FormatAndMount()
	second := vhdxtest.New(t).FormatAndMount()

	for _, mnt := range []string{first, second} {
		require.NoError(t, os.WriteFile(filepath.Join(mnt, "hello.txt"), []byte("hello "+mnt), 0o600))
	}

	exe := buildKopia(t)

	env := testenv.NewCLITest(t, testenv.RepoFormatNotImportant, testenv.NewInProcRunner(t))
	env.RunAndExpectSuccess(t, "repo", "create", "filesystem", "--path", env.RepoDir)

	configDir := filepath.Join(t.TempDir(), "image")
	statePath := filepath.Join(t.TempDir(), "state.json")
	stateDir := filepath.Dir(statePath)
	loc := []string{"--task-folder", testTaskFolder, "--config-dir", configDir, "--state-file", statePath}

	t.Cleanup(func() {
		for _, name := range []string{"Image create", "Image create 2", "Image check"} {
			_ = schedule.Delete(context.Background(), testTaskFolder+`\`+name)
		}
	})

	env.RunAndExpectSuccess(t, append([]string{
		"image", "schedule", "install", first, "--at", "03:17",
		"--disk-schedule", second + "=04:23/sat", "--check-day", "none", "--kopia-exe", exe,
	}, loc...)...)

	settings, err := schedule.ReadSettings(schedule.SettingsPath(stateDir))
	require.NoError(t, err)
	require.Equal(t, []string{first, second}, settings.Volumes)
	require.Equal(t, []schedule.DiskSchedule{
		{Volumes: []string{first}, At: "03:17", Task: "Image create"},
		{Volumes: []string{second}, At: "04:23", Days: []string{"Saturday"}, Task: "Image create 2"},
	}, settings.Disks)

	props, err := schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.NoError(t, err)
	require.Contains(t, props["Next Run Time"], "3:17")

	props, err = schedule.Query(t.Context(), testTaskFolder+`\Image create 2`)
	require.NoError(t, err)
	require.Contains(t, props["Next Run Time"], "4:23")
	require.Equal(t, "SYSTEM", props["Run As User"])

	// both start now: the one that finds the other running waits for it
	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "run"}, loc...)...)

	// image list shows each disk's source, then its images, indented
	var images []string

	require.Eventually(t, func() bool {
		images = nil

		for _, l := range env.RunAndExpectSuccess(t, "image", "list") {
			if strings.HasPrefix(l, " ") {
				images = append(images, l)
			}
		}

		return len(images) == 2
	}, 8*time.Minute, 3*time.Second, "both disks were not imaged; logs are in %v", filepath.Join(configDir, "logs"))

	require.Eventually(t, func() bool {
		running, rerr := disksource.IsRunning(statePath)
		return rerr == nil && !running
	}, time.Minute, time.Second)

	st, err := disksource.ReadRunStatus(disksource.StatusPath(statePath))
	require.NoError(t, err)

	if !st.Success {
		dumpLogs(t, filepath.Join(configDir, "logs"))
	}

	require.True(t, st.Success, "scheduled run failed: %v", st.Error)
	require.Len(t, st.Images, 1, "the last run imaged its own disk only")

	// one schedule for both: the second task goes away
	env.RunAndExpectSuccess(t, append([]string{
		"image", "schedule", "install", first, second, "--at", "03:17", "--check-day", "none", "--kopia-exe", exe,
	}, loc...)...)

	_, err = schedule.Query(t.Context(), testTaskFolder+`\Image create 2`)
	require.ErrorIs(t, err, schedule.ErrTaskNotFound)

	settings, err = schedule.ReadSettings(schedule.SettingsPath(stateDir))
	require.NoError(t, err)
	require.Equal(t, []schedule.DiskSchedule{{Volumes: []string{first, second}, At: "03:17", Task: "Image create"}}, settings.Disks)

	env.RunAndExpectSuccess(t, append([]string{"image", "schedule", "remove"}, loc...)...)

	_, err = schedule.Query(t.Context(), testTaskFolder+`\Image create`)
	require.ErrorIs(t, err, schedule.ErrTaskNotFound)
}
