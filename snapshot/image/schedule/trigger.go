package schedule

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/pkg/errors"
)

// When is when a task runs: a time of day, HH:MM, on weekdays named as
// time.Weekday names them, none for every day.
type When struct {
	At   string   `json:"at"`
	Days []string `json:"days,omitempty"`
}

// Same reports whether w and o are the same times, whatever the order and
// spelling of the days.
func (w When) Same(o When) bool {
	return w.At == o.At && slices.Equal(normalizedDays(w.Days), normalizedDays(o.Days))
}

// String describes w, e.g. "on Friday at 22:30" or "every day at 02:00".
func (w When) String() string {
	days := normalizedDays(w.Days)
	if len(days) == 0 {
		return "every day at " + w.At
	}

	return "on " + strings.Join(days, ", ") + " at " + w.At
}

// normalizedDays returns days as time.Weekday names in week order, none
// when they are every day of the week. A name it does not know is kept as
// it is, so that it never matches a day.
func normalizedDays(days []string) []string {
	var known []time.Weekday

	var unknown []string

	for _, d := range days {
		if w, ok := weekdayNamed(d); ok {
			known = append(known, w)
		} else {
			unknown = append(unknown, d)
		}
	}

	slices.Sort(known)
	known = slices.Compact(known)

	const week = 7
	if len(known) == week && len(unknown) == 0 {
		return nil
	}

	out := make([]string, 0, len(known)+len(unknown))
	for _, w := range known {
		out = append(out, w.String())
	}

	return append(out, unknown...)
}

// TaskTimes is the triggers of a task, as Task Scheduler keeps them.
type TaskTimes struct {
	// When is when the task runs, if Describable.
	When When

	// Describable is set when the task has a single enabled trigger that
	// runs it once a day, every day or on some weekdays, as kopia installs:
	// a When describes only those.
	Describable bool
}

type taskTriggersXML struct {
	XMLName  xml.Name `xml:"Task"`
	Triggers struct {
		Calendar []calendarTriggerTimesXML `xml:"CalendarTrigger"`
		Other    []struct {
			XMLName xml.Name
			Enabled *bool
		} `xml:",any"`
	}
}

type calendarTriggerTimesXML struct {
	StartBoundary string
	Enabled       *bool
	ByDay         *struct{ DaysInterval int } `xml:"ScheduleByDay"`
	ByWeek        *struct {
		WeeksInterval int
		DaysOfWeek    struct {
			Days []struct {
				XMLName xml.Name
			} `xml:",any"`
		}
	} `xml:"ScheduleByWeek"`
	ByMonth          *struct{} `xml:"ScheduleByMonth"`
	ByMonthDayOfWeek *struct{} `xml:"ScheduleByMonthDayOfWeek"`
	Repetition       *struct {
		Interval string
	}
}

// enabled reports whether an element whose Enabled is e is enabled: it is
// when it does not say.
func enabled(e *bool) bool { return e == nil || *e }

// ParseTaskTimes reads when a task runs from its definition, as
// "schtasks /Query /XML" prints it: text that may say it is UTF-16 without
// being so. Times without a zone are the computer's local time, loc.
func ParseTaskTimes(def []byte, loc *time.Location) (TaskTimes, error) {
	dec := xml.NewDecoder(bytes.NewReader(decodeTaskText(def)))
	// the text is decoded already, whatever its declaration says
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }

	var doc taskTriggersXML
	if err := dec.Decode(&doc); err != nil {
		return TaskTimes{}, errors.Wrap(err, "unable to read the task definition")
	}

	for _, o := range doc.Triggers.Other {
		if enabled(o.Enabled) {
			// a trigger on logon, boot, an event...: not a time of day
			return TaskTimes{}, nil
		}
	}

	var found []When

	for i := range doc.Triggers.Calendar {
		c := &doc.Triggers.Calendar[i]
		if !enabled(c.Enabled) {
			continue
		}

		w, ok := c.when(loc)
		if !ok {
			return TaskTimes{}, nil
		}

		found = append(found, w)
	}

	if len(found) != 1 {
		return TaskTimes{}, nil
	}

	return TaskTimes{When: found[0], Describable: true}, nil
}

// when returns when the trigger runs, if it is once a day, every day or on
// some weekdays.
func (c *calendarTriggerTimesXML) when(loc *time.Location) (When, bool) {
	w, ok := calendarWhen(c.StartBoundary, loc)
	if !ok || c.ByMonth != nil || c.ByMonthDayOfWeek != nil || (c.Repetition != nil && c.Repetition.Interval != "") {
		return When{}, false
	}

	switch {
	case c.ByDay != nil && c.ByDay.DaysInterval == 1:
		return w, true

	case c.ByWeek != nil && c.ByWeek.WeeksInterval == 1:
		for _, d := range c.ByWeek.DaysOfWeek.Days {
			w.Days = append(w.Days, d.XMLName.Local)
		}

		w.Days = normalizedDays(w.Days)

		return w, len(c.ByWeek.DaysOfWeek.Days) > 0

	default:
		// once, every few days or weeks
		return When{}, false
	}
}

// calendarWhen returns the time of day of a trigger's start boundary, in
// loc: one with a zone, as Task Scheduler writes when the trigger is set to
// synchronize across time zones, is converted.
func calendarWhen(startBoundary string, loc *time.Location) (When, bool) {
	s := strings.TrimSpace(startBoundary)

	t, err := time.Parse(time.RFC3339, s)
	if err == nil {
		t = t.In(loc)
	} else if t, err = time.ParseInLocation("2006-01-02T15:04:05", s, loc); err != nil {
		return When{}, false
	}

	return When{At: t.Format("15:04")}, true
}

// decodeTaskText returns a task definition as UTF-8: schtasks prints it as
// text in the console's code page, which for a definition holds only ASCII
// apart from names, and writes UTF-16 to files.
func decodeTaskText(def []byte) []byte {
	if len(def) >= 2 && def[0] == 0xff && def[1] == 0xfe {
		const unitSize = 2

		body := def[2:]
		u := make([]uint16, 0, len(body)/unitSize)

		for i := 0; i+1 < len(body); i += unitSize {
			u = append(u, binary.LittleEndian.Uint16(body[i:]))
		}

		return []byte(string(utf16.Decode(u)))
	}

	return bytes.TrimPrefix(def, []byte{0xef, 0xbb, 0xbf})
}

// Drift is a schedule whose task Task Scheduler runs at other times than
// the settings say, as when the task was changed in Task Scheduler.
type Drift struct {
	Schedule DiskSchedule
	Task     TaskTimes
}

// Drifts returns the schedules of s whose tasks run at other times than s
// records. taskTimes returns the times of a task in s's task folder by its
// name; a task it cannot read is left out.
func (s *Settings) Drifts(taskTimes func(name string) (TaskTimes, error)) []Drift {
	var out []Drift

	for _, d := range s.Schedules() {
		tt, err := taskTimes(d.Task)
		if err != nil {
			continue
		}

		if !tt.Describable || !tt.When.Same(When{At: d.At, Days: d.Days}) {
			out = append(out, Drift{Schedule: d, Task: tt})
		}
	}

	return out
}

// WithTaskTimes returns a copy of s whose schedules have the times their
// tasks run at, of drifts, where they can be described.
func (s *Settings) WithTaskTimes(drifts []Drift) *Settings {
	c := *s
	c.Disks = slices.Clone(s.Schedules())

	for i := range c.Disks {
		for j := range drifts {
			if d := &drifts[j]; d.Schedule.Task == c.Disks[i].Task && d.Task.Describable {
				c.Disks[i].At = d.Task.When.At
				c.Disks[i].Days = d.Task.When.Days
			}
		}
	}

	if len(c.Disks) > 0 {
		c.At, c.Days = c.Disks[0].At, c.Disks[0].Days
	}

	return &c
}

// TaskFolderOrDefault returns the Task Scheduler folder of the tasks.
func (s *Settings) TaskFolderOrDefault() string {
	if s.TaskFolder == "" {
		return DefaultTaskFolder
	}

	return s.TaskFolder
}
