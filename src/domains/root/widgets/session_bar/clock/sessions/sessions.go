package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"orivo/src/systems/files"
	"orivo/src/systems/logx"
)

type Session struct {
	Phase        string    `json:"phase"`
	DurationSecs int       `json:"duration_secs"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
	TodoID       string    `json:"todo_id,omitempty"`
	TodoText     string    `json:"todo_text,omitempty"`
	// Share is the part of a full session that ran when it was ended early
	// with done; zero means a whole one, as every session before it did.
	Share float64 `json:"share,omitempty"`
}

type Stat struct {
	Sessions float64
	Secs     int
}

// History keeps one file per day in dir, named after the date the sessions
// ended on, and counts only the day asked about, so every todo starts each
// day from zero.
type History struct {
	dir      string
	day      string
	sessions float64
	ended    int
	stats    map[string]Stat
	last     Session
	hasLast  bool
}

func Open(dir string) (*History, error) {
	return &History{dir: dir}, migrate(dir)
}

func (h *History) Record(s Session) error {
	day := dayOf(s.EndedAt)
	h.load(day)
	h.add(s)
	s.StartedAt = s.StartedAt.Round(0)
	s.EndedAt = s.EndedAt.Round(0)

	line, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(h.file(day), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = file.Write(append(line, '\n'))
	return err
}

// Count is how many sessions s counts for: its share when it was ended
// early, or one.
func (s Session) Count() float64 {
	if s.Share > 0 {
		return s.Share
	}
	return 1
}

// Format writes a session count with at most one decimal: 2.4, or 3 for a
// whole one.
func Format(count float64) string {
	return strconv.FormatFloat(math.Round(count*10)/10, 'f', -1, 64)
}

// CountOn adds up the work sessions that ended on day, each by its share.
func (h *History) CountOn(day time.Time) float64 {
	h.load(dayOf(day))
	return h.sessions
}

// EndedOn counts the work sessions that ended on day, a short one as one.
func (h *History) EndedOn(day time.Time) int {
	h.load(dayOf(day))
	return h.ended
}

// LastOn returns the session of any phase recorded last on day. ok is false
// when the day has none.
func (h *History) LastOn(day time.Time) (last Session, ok bool) {
	h.load(dayOf(day))
	return h.last, h.hasLast
}

func (h *History) StatOn(day time.Time, todoID string) Stat {
	h.load(dayOf(day))
	return h.stats[todoID]
}

// WorkedToday reads today's file in dir afresh, so a sync in the background
// shares nothing with the clock's own History.
func WorkedToday(dir string) func(todoID string) bool {
	h := &History{dir: dir}
	now := time.Now()
	return func(todoID string) bool {
		return h.StatOn(now, todoID).Sessions > 0
	}
}

// load reads day's file unless it is the one already counted.
func (h *History) load(day string) {
	if day == h.day {
		return
	}
	h.day, h.sessions, h.ended, h.stats = day, 0, 0, map[string]Stat{}
	h.last, h.hasLast = Session{}, false

	file, err := os.Open(h.file(day))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		logx.Error("failed to read %s: %v", h.file(day), err)
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var s Session
		if json.Unmarshal(scanner.Bytes(), &s) == nil {
			h.add(s)
		}
	}
	if err := scanner.Err(); err != nil {
		logx.Error("failed to read %s: %v", h.file(day), err)
	}
}

func (h *History) add(s Session) {
	h.last, h.hasLast = s, true
	if s.Phase != "work" {
		return
	}
	h.sessions += s.Count()
	h.ended++
	if s.TodoID != "" {
		stat := h.stats[s.TodoID]
		stat.Sessions += s.Count()
		stat.Secs += s.DurationSecs
		h.stats[s.TodoID] = stat
	}
}

func (h *History) file(day string) string {
	return filepath.Join(h.dir, day+".jsonl")
}

// migrate splits the single dir.jsonl older versions wrote into one file per
// day. The files are built aside and moved in at once, so a crash midway
// never counts a session twice.
func migrate(dir string) error {
	legacy := dir + ".jsonl"
	raw, err := os.ReadFile(legacy)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Moved in already; only the removal did not happen.
	if _, err := os.Stat(dir); err == nil {
		return os.Remove(legacy)
	}

	days := map[string][]byte{}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var s Session
		if json.Unmarshal(line, &s) == nil {
			day := dayOf(s.EndedAt)
			days[day] = append(append(days[day], line...), '\n')
		}
	}

	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	for day, text := range days {
		if err := os.WriteFile(filepath.Join(tmp, day+".jsonl"), text, 0o600); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return os.Remove(legacy)
}

func dayOf(t time.Time) string {
	return t.Local().Format(time.DateOnly)
}

// Undo takes the last session recorded on day back out of its file and
// returns it. ok is false when the day has none.
func (h *History) Undo(day time.Time) (last Session, ok bool, err error) {
	name := h.file(dayOf(day))
	raw, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return Session{}, false, nil
	}
	if err != nil {
		return Session{}, false, err
	}

	lines := bytes.Split(bytes.TrimRight(raw, "\n"), []byte("\n"))
	i := len(lines) - 1
	for ; i >= 0; i-- {
		// A fresh value each time, so a broken line leaves nothing behind.
		var s Session
		if json.Unmarshal(lines[i], &s) == nil {
			last = s
			break
		}
	}
	if i < 0 {
		return Session{}, false, nil
	}

	var kept []byte
	for _, line := range slices.Delete(lines, i, i+1) {
		kept = append(append(kept, line...), '\n')
	}
	if err := files.WriteAtomic(name, kept); err != nil {
		return Session{}, false, err
	}
	// Count the day again from the file.
	h.day = ""
	return last, true, nil
}
