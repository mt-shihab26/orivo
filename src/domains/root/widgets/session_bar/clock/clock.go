package clock

import (
	"errors"
	"fmt"
	"image/color"
	"sync/atomic"
	"time"

	rl "github.com/gen2brain/raylib-go/raylib"

	"orivo/src/domains/root/core"
	"orivo/src/domains/root/widgets/session_bar/clock/hints"
	"orivo/src/domains/root/widgets/session_bar/clock/ipc"
	"orivo/src/domains/root/widgets/session_bar/clock/notify"
	"orivo/src/domains/root/widgets/session_bar/clock/phase"
	"orivo/src/domains/root/widgets/session_bar/clock/sessions"
	"orivo/src/domains/root/widgets/session_bar/clock/store"
	"orivo/src/domains/root/widgets/session_bar/clock/time_dialog"
	"orivo/src/domains/root/widgets/session_bar/clock/todo_label"
	"orivo/src/systems/config"
	"orivo/src/systems/logx"
	"orivo/src/systems/todoist"
	"orivo/src/systems/todos"
)

const (
	saveEvery = 60
	flushGap  = time.Minute
)

type Clock struct {
	cfg      config.Timer
	fonts    *core.Fonts
	store    *store.Store
	history  *sessions.History
	server   *ipc.Server
	now      func() time.Time
	notify   func(summary, body string)
	progress func(todoID, line string)
	complete func(todoID string) (due time.Time)
	reopen   func(todoID, text string, due time.Time)
	flush    func() bool

	todo   *todo_label.TodoLabel
	reduce *time_dialog.TimeDialog
	add    *time_dialog.TimeDialog
	hints  *hints.Hints

	phase          phase.Phase
	running        bool
	showMillis     bool
	todoID         string
	todoText       string
	remaining      time.Duration
	startedAt      time.Time
	phaseStartedAt time.Time
	sinceSave      float32
	flushWanted    bool
	lastFlush      time.Time
	drawnText      string
	drawnSpan      string
	drawnLast      string
}

func New(cfg config.Timer, fonts *core.Fonts) *Clock {
	c := newClock(cfg, fonts, config.Store(), config.Sessions(), config.TodoistCache())
	c.notify = notify.Send
	c.progress = queueProgress
	c.complete = queueDone
	c.reopen = queueReopen
	c.flush = flushProgress
	return c
}

func newClock(cfg config.Timer, fonts *core.Fonts, storePath, sessionsPath, cachePath string) *Clock {
	history, err := sessions.Open(sessionsPath)
	if err != nil {
		logx.Error("failed to read %s: %v", sessionsPath, err)
	}

	c := &Clock{
		cfg:        cfg,
		fonts:      fonts,
		store:      store.Load(storePath),
		history:    history,
		now:        time.Now,
		showMillis: cfg.ShowMillis,
	}
	c.phase = phase.Named(c.store.Phase())
	c.todoID, c.todoText = c.store.Todo()
	c.restore()

	c.todo = todo_label.New(fonts, c, cachePath)
	c.reduce = time_dialog.New(fonts, c, "Reduce Remaining", rl.KeyD, c.Reduce)
	c.add = time_dialog.New(fonts, c, "Add Time", rl.KeyA, c.Add)
	c.hints = hints.New(fonts, c)
	return c
}

func (c *Clock) Attach() {
	c.fonts.Need(c.todoText)
	c.server = ipc.Serve(config.Socket())
	c.todo.Attach()
	c.reduce.Attach()
	c.add.Attach()
	c.hints.Attach()
	c.publish()
}

func (c *Clock) Detach() {
	c.hints.Detach()
	c.add.Detach()
	c.reduce.Detach()
	c.todo.Detach()
	c.server.Close()
	c.save()
}

func (c *Clock) Update(dt float32) {
	now := c.now()

	// Each dialog reads keys only while no other one is open.
	if !c.todo.DialogOpen() && !c.add.IsOpen() {
		c.reduce.Update(dt)
	}
	if !c.todo.DialogOpen() && !c.reduce.IsOpen() {
		c.add.Update(dt)
	}
	if !c.reduce.IsOpen() && !c.add.IsOpen() {
		c.todo.Update(dt)
	}
	c.hints.Update(dt)

	ctrl := rl.IsKeyDown(rl.KeyLeftControl) || rl.IsKeyDown(rl.KeyRightControl)
	listening := !c.reduce.IsOpen() && !c.add.IsOpen() && !c.todo.DialogOpen() && !ctrl

	if listening {
		for _, k := range []struct {
			key    int32
			action func()
		}{
			{rl.KeySpace, c.Toggle},
			{rl.KeyR, c.Reset},
			{rl.KeyU, c.Undo},
			{rl.KeyN, c.Skip},
			{rl.KeyC, c.Done},
			{rl.KeyM, c.ToggleMillis},
		} {
			if rl.IsKeyPressed(k.key) {
				k.action()
			}
		}
	}

	if c.running && c.Remaining() == 0 {
		c.end(now, c.total(), false)
	}

	c.sinceSave += dt
	if c.sinceSave >= saveEvery {
		c.sinceSave = 0
		c.save()
	}

	// Send at once, but never sooner than flushGap after the last send, so
	// sessions ending close together do not hammer Todoist.
	if c.flushWanted && c.flush != nil && (c.lastFlush.IsZero() || now.Sub(c.lastFlush) >= flushGap) {
		if c.flush() {
			gap := "first sync"
			if !c.lastFlush.IsZero() {
				gap = now.Sub(c.lastFlush).Round(time.Second).String() + " since the last sync"
			}
			logSync("todoist: syncing session progress in the background (%s)", gap)
			c.flushWanted = false
			c.lastFlush = now
		}
	}

	c.publish()
}

func (c *Clock) Draw() {
	screen := core.CurrentScreen()
	s := screen.Scale
	fonts := c.fonts
	accent := c.Accent()
	remaining := c.Remaining()

	// Above the todo line and the hint buttons.
	top, bottom := 92*s, screen.Height-(hints.Height+34)*s
	radius := max(min((bottom-top)/2-6*s, screen.Width*0.38), 40*s)
	cx, cy := screen.Width/2, (top+bottom)/2
	center := rl.Vector2{X: cx, Y: cy}

	// Clicking the clock starts or pauses it, as Space does.
	if core.Hotspot(rl.Rectangle{X: cx - radius, Y: cy - radius, Width: 2 * radius, Height: 2 * radius}) {
		c.Toggle()
		remaining = c.Remaining()
	}

	thickness := max(7*s, 3)
	rl.DrawRing(center, radius-thickness, radius, 0, 360, 96, core.ColorTrack)
	elapsed := 1 - float32(remaining)/float32(c.total())
	if elapsed > 0 {
		rl.DrawRing(center, radius-thickness, radius, -90, -90+360*min(elapsed, 1), 96, accent)
	}

	text := clockText(remaining, c.showMillis)
	c.drawnText = text
	inner := (radius - thickness) * 2 * 0.76
	fonts.EnsureClock(min(inner/(0.6*float32(len(text))), radius*0.62))

	digits := fonts.Clock
	if width := digits.Width(text); width > inner {
		digits.Size *= inner / width
	}
	digits.DrawCentered(text, cx, cy-digits.Size/2, accent)

	fonts.Body.DrawCentered(c.phase.Label(), cx, cy-digits.Size/2-fonts.Body.Size-10*s, accent)

	status, statusColor := "Paused", core.ColorDim
	if c.running {
		status, statusColor = "Running", accent
	}
	statusY := cy + digits.Size/2 + 10*s
	fonts.Body.DrawCentered(status, cx, statusY, statusColor)

	// The current phase's times, then the last session's below them, each
	// on its own line whether or not the other shows.
	spanY := statusY + fonts.Body.Size + 6*s
	span, last := c.spanText(), c.lastText()
	c.drawnSpan, c.drawnLast = span, last
	if span != "" {
		fonts.Small.DrawCentered(fonts.Small.Fit(span, inner), cx, spanY, core.ColorDim)
	}
	if last != "" {
		fonts.Small.DrawCentered(fonts.Small.Fit(last, inner), cx, spanY+fonts.Small.Size+4*s, core.ColorDim)
	}

	c.hints.Draw()
	// The todo line draws the picker after it, and the dialogs come last.
	c.todo.Draw()
	c.reduce.Draw()
	c.add.Draw()
}

func (c *Clock) Accent() color.RGBA {
	return c.phase.Color()
}

func (c *Clock) Remaining() time.Duration {
	if c.startedAt.IsZero() {
		return c.remaining
	}
	return max(c.remaining-c.now().Sub(c.startedAt), 0)
}

func (c *Clock) SessionsToday() float64 {
	return c.history.CountOn(c.now())
}

func (c *Clock) DailyGoal() int {
	return c.cfg.Goal()
}

func (c *Clock) TodoID() string {
	return c.todoID
}

func (c *Clock) TodoText() string {
	return c.todoText
}

func (c *Clock) Stat(todoID string) sessions.Stat {
	return c.history.StatOn(c.now(), todoID)
}

func (c *Clock) SetTodo(id, text string) {
	if c.phase == phase.Work {
		c.stash()
		c.todoID, c.todoText = id, text
		c.enter(c.now())
	} else {
		// A break belongs to the work just done, not to a todo, so it runs
		// on as it is whichever todo is picked.
		c.store.ClearRemaining(c.phase.Name(), c.todoID)
		c.store.ClearPhaseStartedAt(c.phase.Name(), c.todoID)
		c.todoID, c.todoText = id, text
		c.stash()
	}

	c.store.SetTodo(c.todoID, c.todoText)
	c.store.Save()
}

// DropTodo lets go of the selected todo once Todoist no longer has it due,
// and leaves the clock as it is, so a session under way keeps its time
// rather than jumping to another todo's.
func (c *Clock) DropTodo() {
	if c.todoID == "" {
		return
	}
	c.store.ForgetTodo(c.todoID)
	c.todoID, c.todoText = "", ""
	c.stash()
	c.store.SetTodo("", "")
	c.store.Save()
}

func (c *Clock) Reduce(d time.Duration) {
	c.setRemaining(max(c.Remaining()-d, 0))
}

// Add gives time back to the phase, for a stretch the timer ran with no work
// done, up to its full time, so a session never counts for more than one.
func (c *Clock) Add(d time.Duration) {
	c.setRemaining(min(c.Remaining()+d, c.total()))
}

func (c *Clock) setRemaining(remaining time.Duration) {
	c.remaining = remaining
	if c.running {
		c.startedAt = c.now()
	}
	c.store.SetRemaining(c.phase.Name(), c.todoID, c.remaining)
	c.store.Save()
}

// Toggle starts or pauses the timer.
func (c *Clock) Toggle() {
	now := c.now()
	if c.running {
		c.remaining = c.Remaining()
		c.startedAt = time.Time{}
		c.running = false
		c.store.SetRemaining(c.phase.Name(), c.todoID, c.remaining)
		c.store.Save()
		return
	}
	if c.phaseStartedAt.IsZero() {
		c.phaseStartedAt = now
		c.store.SetPhaseStartedAt(c.phase.Name(), c.todoID, now)
		c.store.Save()
	}
	c.startedAt = now
	c.running = true
}

// Reset puts the current phase back to its full time, paused.
func (c *Clock) Reset() {
	c.running = false
	c.rewind()
	c.store.Save()
}

// Skip ends the current phase as if its time had run out.
func (c *Clock) Skip() {
	c.end(c.now(), c.total(), false)
}

func (c *Clock) Done() {
	c.done(c.now())
}

func (c *Clock) Undo() {
	c.undo(c.now())
}

func (c *Clock) PickTodo() {
	c.todo.Pick()
}

func (c *Clock) ClearTodo() {
	c.SetTodo("", "")
}

func (c *Clock) OpenAdd() {
	c.add.Open()
}

func (c *Clock) OpenReduce() {
	c.reduce.Open()
}

func (c *Clock) Sync() {
	c.todo.Sync()
}

func (c *Clock) ToggleMillis() {
	c.showMillis = !c.showMillis
}

// done completes the selected todo, and ends a work session that has run at
// all, counting only the share of it that ran.
func (c *Clock) done(now time.Time) {
	finished := c.todoID != ""
	session := false
	if ran := c.total() - c.Remaining(); c.phase == phase.Work && ran > 0 {
		c.end(now, ran, finished)
		session = true
	} else if finished && c.notify != nil {
		c.notify("Todo Done", c.todoText)
	}
	if finished {
		c.finish(now, session)
	}
}

// end records the phase as a session that ran for ran, and moves on to the
// next phase. finished tells the notification the todo is done too.
func (c *Clock) end(now time.Time, ran time.Duration, finished bool) {
	// Undo now takes back this session, not a todo done before it.
	c.store.ClearLastDone()

	if c.notify != nil {
		summary, body := c.phase.EndMessage()
		if finished {
			summary = "Todo Done"
		}
		if c.todoText != "" {
			body = c.todoText + " — " + body
		}
		c.notify(summary, body)
	}

	started := c.phaseStartedAt
	if started.IsZero() {
		started = now
	}
	session := sessions.Session{
		Phase:        c.phase.Key(),
		DurationSecs: int(ran.Seconds()),
		StartedAt:    started,
		EndedAt:      now,
		TodoID:       c.todoID,
		TodoText:     c.todoText,
	}
	if ran < c.total() {
		session.Share = ran.Seconds() / c.total().Seconds()
	}
	if err := c.history.Record(session); err != nil {
		logx.Error("failed to record session: %v", err)
	}
	if c.progress != nil && c.phase == phase.Work && c.todoID != "" {
		stat := c.history.StatOn(now, c.todoID)
		c.progress(c.todoID, todoist.ProgressTag(stat.Sessions, stat.Secs))
		c.flushWanted = true
	}

	// This todo's time in the phase is spent. Other todos paused in work
	// keep theirs, for when work comes round again.
	c.store.ClearRemaining(c.phase.Name(), c.todoID)
	c.store.ClearPhaseStartedAt(c.phase.Name(), c.todoID)

	switch {
	case c.phase != phase.Work:
		c.phase = phase.Work
		c.running = false
	// A session ended early still counts as one towards the long break.
	case c.history.EndedOn(now)%c.cfg.Interval() == 0:
		c.phase = phase.LongBreak
		c.running = true
	default:
		c.phase = phase.Break
		c.running = true
	}

	c.clearBreaks()
	c.enter(now)
	c.store.SetPhase(c.phase.Name())
	c.store.Save()
}

// undo takes back what was done last today: a todo marked done, with the
// session that ended with it if any, or else the last session.
func (c *Clock) undo(now time.Time) {
	last, ok := c.store.LastDone()
	c.store.ClearLastDone()
	if !ok || !sameDay(last.At, now) {
		c.undoSession(now)
		return
	}

	if last.Session {
		c.undoSession(now)
	} else if c.notify != nil {
		c.notify("Todo Undone", last.TodoText)
	}
	if c.reopen != nil {
		c.reopen(last.TodoID, last.TodoText, last.Due)
		c.flushWanted = true
	}
	c.SetTodo(last.TodoID, last.TodoText)
}

// undoSession takes back the last session recorded today and returns to its
// phase, paused at full time, as if it had never ended.
func (c *Clock) undoSession(now time.Time) {
	last, ok, err := c.history.Undo(now)
	if err != nil {
		logx.Error("failed to undo the last session: %v", err)
		return
	}
	if !ok {
		return
	}

	if c.progress != nil && last.Phase == phase.Work.Key() && last.TodoID != "" {
		// No tag at all once the todo has no session left today.
		tag := ""
		if stat := c.history.StatOn(now, last.TodoID); stat.Sessions > 0 {
			tag = todoist.ProgressTag(stat.Sessions, stat.Secs)
		}
		c.progress(last.TodoID, tag)
		c.flushWanted = true
	}

	c.phase = phase.Keyed(last.Phase)
	if c.notify != nil {
		body := "Back at its start, paused."
		if last.TodoText != "" {
			body = last.TodoText + " — " + body
		}
		c.notify(c.phase.Label()+" Undone", body)
	}
	c.running = false
	c.clearBreaks()
	c.enter(now)
	c.store.SetPhase(c.phase.Name())
	c.store.Save()
}

// finish marks the selected todo done, to be completed in Todoist with the
// next send, and clears it. It is kept for undo, with whether a session
// ended with it.
func (c *Clock) finish(now time.Time, session bool) {
	var due time.Time
	if c.complete != nil {
		due = c.complete(c.todoID)
		c.flushWanted = true
	}
	c.store.SetLastDone(store.Done{TodoID: c.todoID, TodoText: c.todoText, Due: due, Session: session, At: now})
	id := c.todoID
	c.SetTodo("", "")
	c.store.ForgetTodo(id)
	c.store.Save()
}

func (c *Clock) total() time.Duration {
	return c.phase.Duration(c.cfg)
}

// rewind puts the current todo back to the phase's full time, paused.
func (c *Clock) rewind() {
	c.remaining = c.total()
	c.startedAt, c.phaseStartedAt = time.Time{}, time.Time{}
	c.store.ClearRemaining(c.phase.Name(), c.todoID)
	c.store.ClearPhaseStartedAt(c.phase.Name(), c.todoID)
}

// enter takes up the current todo's saved time in the phase, or the full
// time when it has none, so a todo paused in work comes back where it was.
// A running clock counts from now.
func (c *Clock) enter(now time.Time) {
	c.startedAt = time.Time{}
	c.restore()
	if c.running {
		c.startedAt = now
		if c.phaseStartedAt.IsZero() {
			c.phaseStartedAt = now
			c.store.SetPhaseStartedAt(c.phase.Name(), c.todoID, now)
		}
	}
}

// clearBreaks starts every todo's breaks fresh: a break belongs to the
// work just done, not to the todo picked during it.
func (c *Clock) clearBreaks() {
	c.store.ClearPhase(phase.Break.Name())
	c.store.ClearPhase(phase.LongBreak.Name())
}

func (c *Clock) stash() {
	c.store.SetRemaining(c.phase.Name(), c.todoID, c.Remaining())
	if !c.phaseStartedAt.IsZero() {
		c.store.SetPhaseStartedAt(c.phase.Name(), c.todoID, c.phaseStartedAt)
	}
}

func (c *Clock) restore() {
	remaining, ok := c.store.Remaining(c.phase.Name(), c.todoID)
	if !ok {
		remaining = c.total()
	}
	c.remaining = remaining
	c.phaseStartedAt, _ = c.store.PhaseStartedAt(c.phase.Name(), c.todoID)
}

func (c *Clock) save() {
	c.stash()
	c.store.Save()
}

func (c *Clock) publish() {
	status := ipc.Status{
		Phase:            c.phase.Key(),
		Label:            c.phase.Label(),
		IsRunning:        c.running,
		RemainingMillis:  c.Remaining().Milliseconds(),
		SessionsToday:    c.SessionsToday(),
		DailySessionGoal: c.DailyGoal(),
	}
	if c.todoID != "" {
		id, text := c.todoID, c.todoText
		status.TodoID = &id
		status.TodoText = &text
	}
	c.server.Publish(status)
}

// queueProgress only writes the line to the outbox; flushProgress sends it
// with whatever else is queued.
func queueProgress(todoID, line string) {
	if err := (todoist.Outbox{Path: config.TodoistOutbox()}).Add(todoID, line); err != nil {
		logx.Error("failed to queue Todoist progress: %v", err)
	}
}

// queueDone writes the todo to the completions flushProgress sends, and takes
// it out of the cache at once, so the picker no longer offers it. It returns
// the date the todo was due, for undo to put it back with.
func queueDone(todoID string) time.Time {
	if err := (todoist.Completions{Path: config.TodoistDone()}).Add(todoID); err != nil {
		logx.Error("failed to queue the Todoist completion: %v", err)
		return time.Time{}
	}
	removed, _, err := todos.Cache{Path: config.TodoistCache()}.Remove(todoID)
	if err != nil {
		logx.Error("failed to drop the done todo from the cache: %v", err)
	}
	return removed.Due
}

// queueReopen takes back the todo's completion, reopening it in Todoist with
// the next send if it was already sent, and puts it back in the cache, so
// the picker offers it and a sync before that send does not drop it.
func queueReopen(todoID, text string, due time.Time) {
	if err := (todoist.Completions{Path: config.TodoistDone()}).Reopen(todoID); err != nil {
		logx.Error("failed to queue reopening the Todoist task: %v", err)
	}
	if due.IsZero() {
		y, m, d := time.Now().Date()
		due = time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	}
	if err := (todos.Cache{Path: config.TodoistCache()}).Put(todos.Todo{ID: todoID, Text: text, Due: due}); err != nil {
		logx.Error("failed to put the undone todo back in the cache: %v", err)
	}
}

// sameDay reports whether a and b fall on the same local date.
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Local().Date()
	by, bm, bd := b.Local().Date()
	return ay == by && am == bm && ad == bd
}

var flushing atomic.Bool

// logSync is swapped out in tests so they do not write to the real log.
var logSync = logx.Info

// flushProgress sends the outbox to Todoist in the background. It reports
// false when the last flush is still out, so the caller tries again later;
// what fails stays queued for the next session or sync.
func flushProgress() bool {
	if !flushing.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer flushing.Store(false)
		err := todoist.PushProgress(config.TodoistAuth(), config.TodoistOutbox(), config.TodoistDone())
		if err != nil && !errors.Is(err, todoist.ErrNotConnected) {
			logx.Warn("failed to update Todoist progress: %v", err)
		}
	}()
	return true
}

func clockText(remaining time.Duration, showMillis bool) string {
	if showMillis {
		millis := remaining.Milliseconds()
		return fmt.Sprintf("%02d:%02d.%02d", millis/60000, millis/1000%60, millis%1000/10)
	}
	secs := int64((remaining + time.Second - 1) / time.Second)
	return fmt.Sprintf("%02d:%02d", secs/60, secs%60)
}

// spanText is when the phase started and when it will end, such as
// "09:00 – 09:25", or empty before it has started. The end is now plus the
// time left, so while paused it moves on with the clock.
func (c *Clock) spanText() string {
	if c.phaseStartedAt.IsZero() {
		return ""
	}
	start := c.phaseStartedAt.Local()
	end := c.now().Add(c.Remaining()).Local()
	return start.Format("15:04") + " – " + end.Format("15:04")
}

// lastText is the phase and times of the last session recorded today, such
// as "Last Work Session 09:00 – 09:25", or empty when today has none.
func (c *Clock) lastText() string {
	last, ok := c.history.LastOn(c.now())
	if !ok {
		return ""
	}
	return "Last " + phase.Keyed(last.Phase).Label() + " " +
		last.StartedAt.Local().Format("15:04") + " – " + last.EndedAt.Local().Format("15:04")
}

// Changed reports whether the clock looks different from its last Draw: a
// running timer once a second, or every hundredth while it shows
// milliseconds, a paused one as its end time moves on a minute, and any
// clock once a session is recorded or undone.
func (c *Clock) Changed() bool {
	return clockText(c.Remaining(), c.showMillis) != c.drawnText ||
		c.spanText() != c.drawnSpan || c.lastText() != c.drawnLast || c.todo.Changed()
}

// Next returns how long until the clock looks different on its own: the next
// second of a running timer, the next hundredth while it shows milliseconds
// (the clock shows hundredths, cut down rather than rounded), or
// 0 while it is paused.
func (c *Clock) Next() time.Duration {
	switch {
	case !c.running:
		return 0
	case c.showMillis:
		return c.Remaining()%(10*time.Millisecond) + time.Millisecond
	}
	// The shown seconds round up, so they change as a whole second passes.
	return c.Remaining()%time.Second + time.Millisecond
}
