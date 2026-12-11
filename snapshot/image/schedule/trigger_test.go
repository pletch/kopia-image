package schedule_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/snapshot/image/schedule"
)

// taskDef is a task definition with triggers, as schtasks /Query /XML
// prints it: text that declares UTF-16 without being so.
func taskDef(triggers string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-16"?>` + "\r\r\n" +
		`<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\r\r\n" +
		`  <Triggers>` + triggers + `</Triggers>` + "\r\r\n" +
		`  <Actions Context="Author"><Exec><Command>kopia.exe</Command></Exec></Actions>` + "\r\r\n" +
		`</Task>`)
}

func TestParseTaskTimes(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)

	cases := []struct {
		name     string
		triggers string
		want     schedule.TaskTimes
	}{
		{
			name: "weekly, as kopia installs",
			triggers: `<CalendarTrigger><StartBoundary>2026-12-04T22:31:00</StartBoundary>
				<ScheduleByWeek><WeeksInterval>1</WeeksInterval><DaysOfWeek><Wednesday /></DaysOfWeek></ScheduleByWeek></CalendarTrigger>`,
			want: schedule.TaskTimes{When: schedule.When{At: "22:31", Days: []string{"Wednesday"}}, Describable: true},
		},
		{
			name: "weekly on several days, in week order",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T02:00:00</StartBoundary><Enabled>true</Enabled>
				<ScheduleByWeek><DaysOfWeek><Friday /><Monday /></DaysOfWeek><WeeksInterval>1</WeeksInterval></ScheduleByWeek></CalendarTrigger>`,
			want: schedule.TaskTimes{When: schedule.When{At: "02:00", Days: []string{"Monday", "Friday"}}, Describable: true},
		},
		{
			name:     "daily",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T03:17:00</StartBoundary><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger>`,
			want:     schedule.TaskTimes{When: schedule.When{At: "03:17"}, Describable: true},
		},
		{
			name:     "synchronized across time zones",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-21T03:30:00Z</StartBoundary><ScheduleByWeek><WeeksInterval>1</WeeksInterval><DaysOfWeek><Saturday /></DaysOfWeek></ScheduleByWeek></CalendarTrigger>`,
			want:     schedule.TaskTimes{When: schedule.When{At: "22:30", Days: []string{"Saturday"}}, Describable: true},
		},
		{
			name: "a disabled trigger is left out",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T23:00:00</StartBoundary><Enabled>false</Enabled><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger>
				<CalendarTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary><ScheduleByWeek><WeeksInterval>1</WeeksInterval><DaysOfWeek><Friday /></DaysOfWeek></ScheduleByWeek></CalendarTrigger>`,
			want: schedule.TaskTimes{When: schedule.When{At: "22:30", Days: []string{"Friday"}}, Describable: true},
		},
		{
			name: "two triggers",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T23:00:00</StartBoundary><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger>
				<CalendarTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger>`,
		},
		{
			name:     "every other week",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary><ScheduleByWeek><WeeksInterval>2</WeeksInterval><DaysOfWeek><Friday /></DaysOfWeek></ScheduleByWeek></CalendarTrigger>`,
		},
		{
			name:     "monthly",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary><ScheduleByMonth><DaysOfMonth><Day>1</Day></DaysOfMonth></ScheduleByMonth></CalendarTrigger>`,
		},
		{
			name:     "once",
			triggers: `<TimeTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary></TimeTrigger>`,
		},
		{
			name: "also at logon",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T22:30:00</StartBoundary><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger>
				<LogonTrigger><Enabled>true</Enabled></LogonTrigger>`,
		},
		{
			name: "every day of the week is every day",
			triggers: `<CalendarTrigger><StartBoundary>2026-11-20T01:00:00</StartBoundary><ScheduleByWeek><WeeksInterval>1</WeeksInterval><DaysOfWeek>
				<Sunday /><Monday /><Tuesday /><Wednesday /><Thursday /><Friday /><Saturday /></DaysOfWeek></ScheduleByWeek></CalendarTrigger>`,
			want: schedule.TaskTimes{When: schedule.When{At: "01:00"}, Describable: true},
		},
		{
			name: "none",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := schedule.ParseTaskTimes(taskDef(tc.triggers), est)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseTaskTimesUTF16(t *testing.T) {
	task := &schedule.Task{Name: `\Kopia\Image create`, Command: "kopia.exe", At: time.Date(0, 1, 1, 22, 30, 0, 0, time.UTC), Days: []time.Weekday{time.Friday}}

	def, err := task.XML(time.Date(2026, 12, 11, 7, 0, 0, 0, time.Local))
	require.NoError(t, err)

	got, err := schedule.ParseTaskTimes(def, time.Local)
	require.NoError(t, err)
	require.Equal(t, schedule.TaskTimes{When: schedule.When{At: "22:30", Days: []string{"Friday"}}, Describable: true}, got)
}

func TestParseTaskTimesInvalid(t *testing.T) {
	_, err := schedule.ParseTaskTimes([]byte("not a task"), time.Local)
	require.Error(t, err)
}

func TestSettingsDrifts(t *testing.T) {
	s := &schedule.Settings{
		Volumes: []string{"C:", "D:"},
		At:      "23:00",
		Days:    []string{"Thursday"},
		Disks: []schedule.DiskSchedule{
			{Volumes: []string{"C:"}, At: "23:00", Days: []string{"Thursday"}, Task: "Image create"},
			{Volumes: []string{"D:"}, At: "04:00", Task: "Image create 2"},
		},
	}

	tasks := map[string]schedule.TaskTimes{
		"Image create":   {When: schedule.When{At: "22:30", Days: []string{"Friday"}}, Describable: true},
		"Image create 2": {When: schedule.When{At: "04:00"}, Describable: true},
	}

	taskTimes := func(name string) (schedule.TaskTimes, error) {
		tt, ok := tasks[name]
		if !ok {
			return schedule.TaskTimes{}, schedule.ErrTaskNotFound
		}

		return tt, nil
	}

	drifts := s.Drifts(taskTimes)
	require.Equal(t, []schedule.Drift{{Schedule: s.Disks[0], Task: tasks["Image create"]}}, drifts)

	fixed := s.WithTaskTimes(drifts)
	require.Equal(t, "22:30", fixed.At)
	require.Equal(t, []string{"Friday"}, fixed.Days)
	require.Equal(t, []schedule.DiskSchedule{
		{Volumes: []string{"C:"}, At: "22:30", Days: []string{"Friday"}, Task: "Image create"},
		{Volumes: []string{"D:"}, At: "04:00", Task: "Image create 2"},
	}, fixed.Disks)

	// s itself is unchanged
	require.Equal(t, "23:00", s.Disks[0].At)

	// a task it cannot describe drifts, but keeps the saved times
	tasks["Image create 2"] = schedule.TaskTimes{}
	drifts = s.Drifts(taskTimes)
	require.Len(t, drifts, 2)
	require.Equal(t, "04:00", s.WithTaskTimes(drifts).Disks[1].At)

	// a missing task is left out
	delete(tasks, "Image create")
	require.Len(t, s.Drifts(taskTimes), 1)
}

func TestSettingsDriftsLegacy(t *testing.T) {
	// settings written before Disks have one schedule, for the single task
	s := &schedule.Settings{Volumes: []string{"C:"}, At: "23:00", Days: []string{"Thu"}}

	drifts := s.Drifts(func(name string) (schedule.TaskTimes, error) {
		require.Equal(t, schedule.CreateTaskName, name)
		return schedule.TaskTimes{When: schedule.When{At: "23:00", Days: []string{"Thursday"}}, Describable: true}, nil
	})
	require.Empty(t, drifts, "the same days, spelled otherwise")
}

func TestWhenString(t *testing.T) {
	require.Equal(t, "on Monday, Friday at 22:30", schedule.When{At: "22:30", Days: []string{"fri", "Monday"}}.String())
	require.Equal(t, "every day at 02:00", schedule.When{At: "02:00"}.String())
}
