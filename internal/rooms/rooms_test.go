package rooms

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/config"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// manualClock holds time still so positions are arithmetic, not waits; the
// Manager reads it for every stamp. A test moves it with Advance and then calls
// tick, which is what the real loop does once a second.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward without running a beat.
func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fixture struct {
	t     *testing.T
	m     *Manager
	clock *manualClock
	db    *store.DB
	cfg   *config.Config
}

func newFixture(t *testing.T, mutate func(*config.Config)) *fixture {
	t.Helper()
	db, err := store.Open("file:rooms-" + uuid.NewString() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Default()
	cfg.StorageDir = t.TempDir()
	if mutate != nil {
		mutate(cfg)
	}
	logger := slog.New(slog.DiscardHandler)
	manager := NewManager(cfg, db, logger)
	manager.grace = 10 * time.Millisecond
	// The room's clock is what most of these are about; the crossfade's own
	// tests turn it back on.
	manager.crossfadeDefault = 0
	manager.fadeOutDefault = 0
	clock := newManualClock()
	manager.SetClock(clock)

	t.Cleanup(func() {
		manager.Close()
		_ = db.Close()
	})
	return &fixture{t: t, m: manager, clock: clock, db: db, cfg: cfg}
}

// track creates a canonical track with a known length.
func (f *fixture) track(title string, durationMs int64) *store.Track {
	f.t.Helper()
	track := &store.Track{Title: title, DurationMs: durationMs}
	if err := f.db.CreateTrack(context.Background(), track); err != nil {
		f.t.Fatal(err)
	}
	return track
}

func guest(id string) Member { return Member{ID: id, Name: id} }

func (f *fixture) create(name string, controls Controls, password string, host Member) *Snapshot {
	f.t.Helper()
	snapshot, err := f.m.Create(name, controls, password, host)
	if err != nil {
		f.t.Fatal(err)
	}
	return snapshot
}

func (f *fixture) enqueue(roomID, memberID string, trackIDs ...uuid.UUID) *Snapshot {
	f.t.Helper()
	snapshot, err := f.m.EnqueueMany(context.Background(), roomID, memberID, trackIDs)
	if err != nil {
		f.t.Fatalf("enqueue: %v", err)
	}
	return snapshot
}

// tick runs one beat of every room's clock, which is what the Manager's own
// loop does once a second.
func (f *fixture) tick() { f.m.tick(f.clock.Now().UnixMilli()) }

// play moves the clock forward a beat at a time, as the server does: a song
// that ends is followed by the next one then, not at the end of a long jump.
func (f *fixture) play(d time.Duration) {
	for step := 5 * time.Second; d > 0; d -= step {
		if d < step {
			step = d
		}
		f.advance(step)
	}
}

// advance moves the clock forward and runs one beat.
func (f *fixture) advance(d time.Duration) {
	f.clock.Advance(d)
	f.tick()
}

func (f *fixture) get(roomID string) *Snapshot {
	f.t.Helper()
	snapshot, err := f.m.Get(roomID)
	if err != nil {
		f.t.Fatalf("get: %v", err)
	}
	return snapshot
}

// attach gives a member a live event socket: the room plays to a listener and
// the tick is willing to move it on.
func (f *fixture) attach(memberID string) { f.m.Connect(memberID, "") }

// detach takes a member's last socket away, leaving them a member: a listener
// whose tab closed, not somebody who left.
func (f *fixture) detach(memberID string) { f.m.Disconnect(memberID) }

// longGrace keeps a detached member from being reaped mid-test, so a test can
// hold a room in the "nobody listening" state it is about.
func (f *fixture) longGrace() { f.m.grace = time.Hour }

// waitEvent reads the next event of the given type, skipping the rest.
func waitEvent(t *testing.T, ch <-chan Event, kind EventType) Event {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case event, ok := <-ch:
			if !ok {
				t.Fatalf("event stream closed while waiting for %s", kind)
			}
			if event.Type == kind {
				return event
			}
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatalf("no %s event", kind)
	return Event{}
}

func drain(ch <-chan Event) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestCreateJoinLeaveLifecycle(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "sesame", host)
	if room.Host != host.ID || room.MemberCount != 1 || !room.HasPassword {
		t.Fatalf("created room = %+v", room)
	}
	if len(f.m.List()) != 1 {
		t.Fatalf("list = %d rooms", len(f.m.List()))
	}

	if _, err := f.m.Join(room.ID, guest("bob"), "wrong", ""); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("blank password: %v", err)
	}
	joined, err := f.m.Join(room.ID, guest("bob"), "sesame", "")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if joined.MemberCount != 2 || len(joined.Members) != 2 {
		t.Fatalf("joined room = %+v", joined)
	}

	if _, err := f.m.Get("nope"); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("unknown room: %v", err)
	}

	// The first leave keeps the room; the last closes it, and closing is not an
	// error to the caller.
	if _, err := f.m.Leave(room.ID, "bob"); err != nil {
		t.Fatalf("leave: %v", err)
	}
	if _, err := f.m.Leave(room.ID, host.ID); err != nil {
		t.Fatalf("last leave: %v", err)
	}
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("closed room: %v", err)
	}
}

func TestEnqueueMixesQueuesFairly(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}

	events, cancel := f.m.Subscribe()
	defer cancel()

	a1 := f.track("a1", 100_000)
	a2 := f.track("a2", 100_000)
	b1 := f.track("b1", 100_000)
	b2 := f.track("b2", 100_000)

	f.enqueue(room.ID, host.ID, a1.ID, a2.ID)
	event := waitEvent(t, events, EventQueueUpdated)
	data := event.Data.(map[string]any)
	if data["memberId"] != host.ID {
		t.Fatalf("queue event names %v", data["memberId"])
	}
	if queue := data["memberQueue"].([]QueueItem); len(queue) != 2 {
		t.Fatalf("member queue = %d items", len(queue))
	}
	// Enqueue starts the room: the server is the clock now, so a room with a
	// queue and somebody in it plays - there is no host sync to wait for.
	state := f.get(room.ID)
	if state.Current == nil || state.Current.Item.Title != "a1" {
		t.Fatalf("the room did not start on its own enqueue: %+v", state.Current)
	}
	for _, item := range state.MasterQueue {
		if item.ID == state.Current.Item.ID {
			t.Fatalf("the song on is still in the order: %+v", state.MasterQueue)
		}
	}

	f.enqueue(room.ID, "bob", b1.ID, b2.ID)
	snapshot := f.get(room.ID)
	got := make([]string, 0, 4)
	for _, item := range snapshot.MasterQueue {
		got = append(got, item.Title)
	}
	// The song on has charged its member a turn, so the fresh mix starts with
	// the member who has not had one yet.
	want := []string{"b1", "a2", "b2"}
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("play order = %v, want %v", got, want)
		}
	}
}

// A room with somebody listening starts its first queued song by itself, and
// the tick moves it on when the song's length elapses.
func TestTheServerStartsAndAdvancesTheRoom(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	f.attach(host.ID)
	first := f.track("first", 30_000)
	second := f.track("second", 30_000)
	f.enqueue(room.ID, host.ID, first.ID, second.ID)

	state := f.get(room.ID)
	if state.Current == nil || state.Current.Item.TrackID != first.ID {
		t.Fatalf("the room did not start its queue: %+v", state.Current)
	}
	if !state.Current.Started || state.Current.Paused {
		t.Fatalf("the current song is not running: %+v", state.Current)
	}
	if state.Current.PositionMs != 0 {
		t.Fatalf("current position = %d, want 0", state.Current.PositionMs)
	}

	f.advance(29 * time.Second)
	state = f.get(room.ID)
	if state.Current.Item.TrackID != first.ID {
		t.Fatalf("the room moved on before the song was over")
	}
	if state.Current.PositionMs != 29_000 {
		t.Fatalf("position after 29s = %d", state.Current.PositionMs)
	}

	f.advance(2 * time.Second)
	state = f.get(room.ID)
	if state.Current == nil || state.Current.Item.TrackID != second.ID {
		t.Fatalf("the room did not move on: %+v", state.Current)
	}
	if !state.Current.Started || state.Current.Paused {
		t.Fatalf("the next song is not running: %+v", state.Current)
	}
	if len(state.MasterQueue) != 0 {
		t.Fatalf("the song on is in the order after an advance: %+v", state.MasterQueue)
	}
	// The played item left its owner's queue as well as the play order.
	if len(state.Queues[host.ID]) != 1 || state.Queues[host.ID][0].TrackID != second.ID {
		t.Fatalf("played item remained in the queue: %+v", state.Queues[host.ID])
	}
}

// The play order keeps its place when an item is dropped: the room plays one
// track per member per pass, and item ids tell two copies of one track apart.
func TestAdvanceKeepsTurnOrderAndDropsFromQueue(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach(host.ID)
	first := f.track("first", 10_000)
	repeated := f.track("repeated", 10_000)
	middle := f.track("middle", 10_000)
	f.enqueue(room.ID, host.ID, first.ID, repeated.ID, repeated.ID)
	f.enqueue(room.ID, "bob", middle.ID)

	state := f.get(room.ID)
	if state.Current == nil || state.Current.Item.Title != "first" {
		t.Fatalf("the room did not start on the first song: %+v", state.Current)
	}
	want := []string{"middle", "repeated", "repeated"}
	if len(state.MasterQueue) != len(want) {
		t.Fatalf("mixed queue size = %d, want %d", len(state.MasterQueue), len(want))
	}
	for i, title := range want {
		if state.MasterQueue[i].Title != title {
			t.Fatalf("mixed queue = %+v, want title %q at %d", state.MasterQueue, title, i)
		}
	}
	firstRepeat, secondRepeat := state.MasterQueue[1], state.MasterQueue[2]
	if firstRepeat.ID == secondRepeat.ID || firstRepeat.TrackID != secondRepeat.TrackID {
		t.Fatalf("duplicate queue entries = %+v, %+v", firstRepeat, secondRepeat)
	}

	f.advance(11 * time.Second)
	if got := f.get(room.ID).Current.Item.TrackID; got != middle.ID {
		t.Fatalf("second song = %s", got)
	}
	f.advance(11 * time.Second)
	if got := f.get(room.ID).Current.Item.ID; got != firstRepeat.ID {
		t.Fatalf("third song = %s, want the first copy", got)
	}
	f.advance(11 * time.Second)
	if got := f.get(room.ID).Current.Item.ID; got != secondRepeat.ID {
		t.Fatalf("fourth song = %s, want the second copy", got)
	}
	f.advance(11 * time.Second)
	state = f.get(room.ID)
	if state.Current != nil || len(state.MasterQueue) != 0 {
		t.Fatalf("idle room after the last song = %+v", state)
	}
}

// The tick republishes the position every beat, so a client that missed an
// event is corrected by the next one; the played item's queue rides that beat.
func TestTickPublishesTheHeartbeatAndTheDroppedQueue(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	f.attach(host.ID)
	first := f.track("first", 10_000)
	second := f.track("second", 10_000)
	f.enqueue(room.ID, host.ID, first.ID, second.ID)

	events, cancel := f.m.Subscribe()
	defer cancel()

	// A beat with nothing to change is still a heartbeat.
	f.advance(1 * time.Second)
	beat := waitEvent(t, events, EventPlayback)
	data := beat.Data.(map[string]any)
	if view := data["current"].(*PlaybackView); view == nil || view.PositionMs != 1_000 {
		t.Fatalf("heartbeat view = %+v", data["current"])
	}

	// The beat that ends the song carries the queue it dropped.
	f.advance(10 * time.Second)
	dropped := waitEvent(t, events, EventQueueUpdated)
	if qdata := dropped.Data.(map[string]any); qdata["memberId"] != host.ID {
		t.Fatalf("advance queue event = %+v", qdata)
	}
	if view := f.get(room.ID).Current; view == nil || view.Item.TrackID != second.ID {
		t.Fatalf("the beat did not start the next song: %+v", view)
	}
}

// A song whose length the server never learned still moves the room on, after
// the fallback window rather than never.
func TestUnknownDurationUsesTheFallbackWindow(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	f.attach(host.ID)
	unknown := &store.Track{Title: "no length"}
	if err := f.db.CreateTrack(context.Background(), unknown); err != nil {
		t.Fatal(err)
	}
	next := f.track("next", 10_000)
	f.enqueue(room.ID, host.ID, unknown.ID, next.ID)

	f.advance(time.Duration(unknownDurationFallbackMs-1000) * time.Millisecond)
	if got := f.get(room.ID).Current.Item.TrackID; got != unknown.ID {
		t.Fatalf("the room moved on early: %s", got)
	}
	f.advance(2 * time.Second)
	if got := f.get(room.ID).Current.Item.TrackID; got != next.ID {
		t.Fatalf("the fallback window never elapsed: %s", got)
	}
}

// A room with somebody in it keeps its own time, socket or no socket: a browser
// that dropped its connection must not stop the music for the people in the
// room. (The case this replaces - a room nobody is listening to is left alone -
// is gone: a member with no socket is removed after the grace, and a room with
// no members is closed, so "nobody to play to" is not a state a live room is in.
// The queue is still never spent on an empty room, because an empty room is not
// a room.)
func TestServerKeepsTimeWithASocketDown(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	first := f.track("first", 30_000)
	second := f.track("second", 30_000)
	f.enqueue(room.ID, host.ID, first.ID, second.ID)

	f.advance(31 * time.Second)
	state := f.get(room.ID)
	if state.Current == nil {
		t.Fatal("a room with somebody in it never started")
	}
	// 30-second songs, 31 seconds on: the first one has finished and the room
	// has moved on by itself, with no socket ever registered.
	if got := state.Current.Item.TrackID; got != second.ID {
		t.Fatalf("the room did not move on by itself: %s", got)
	}
}

// A queue change carries the room's play order as `master`, and it is exactly
// the order the snapshot carries: the server is its only author, so a client
// renders it rather than deriving one it can disagree with. The order holds
// through an enqueue, an advance and a member leaving.
func TestQueueEventsCarryTheRoomsOrder(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach(host.ID)
	// The room is already playing before the subscription, so an enqueue below
	// does not also start a song and move the order out from under the event.
	f.enqueue(room.ID, host.ID, f.track("running", 600_000).ID)

	events, cancel := f.m.Subscribe()
	defer cancel()

	sameOrder := func(a, b []QueueItem) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].ID != b[i].ID {
				return false
			}
		}
		return true
	}
	assertOrderMatches := func(label string) {
		t.Helper()
		event := waitEvent(t, events, EventQueueUpdated)
		data := event.Data.(map[string]any)
		order, ok := data["master"].([]QueueItem)
		if !ok {
			t.Fatalf("%s: a queue change carried no play order: %+v", label, data)
		}
		if want := f.get(room.ID).MasterQueue; !sameOrder(order, want) {
			t.Fatalf("%s: event order = %+v, room order = %+v", label, order, want)
		}
	}

	f.enqueue(room.ID, host.ID, f.track("queued", 600_000).ID)
	assertOrderMatches("enqueue")

	f.advance(601 * time.Second) // the running song ends; the beat carries the order it changed
	assertOrderMatches("advance")

	if _, err := f.m.Leave(room.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	assertOrderMatches("leave")
}

// The order is who waited longest, not who has played least: a member who has
// already had two turns yields to one who has never had a turn.
func TestMemberWhoHasPlayedYieldsToWhoHasNot(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach(host.ID)
	first := f.track("first", 10_000)
	second := f.track("second", 10_000)
	third := f.track("third", 10_000)
	f.enqueue(room.ID, host.ID, first.ID, second.ID, third.ID)

	// The host's first two songs have had their turn; the third is on.
	f.advance(11 * time.Second)

	bobSong := f.track("bob song", 600_000)
	f.enqueue(room.ID, "bob", bobSong.ID)

	state := f.get(room.ID)
	titles := make([]string, 0, len(state.MasterQueue))
	for _, item := range state.MasterQueue {
		titles = append(titles, item.Title)
	}
	// Bob has never played, so his song is ahead of the host's remaining one.
	want := []string{"bob song", "third"}
	if len(titles) != len(want) {
		t.Fatalf("order = %v, want %v", titles, want)
	}
	for i := range want {
		if titles[i] != want[i] {
			t.Fatalf("order = %v, want %v", titles, want)
		}
	}
}

// A room with nothing to play stays open while its host is connected - they
// may be about to queue something - and ends once its host has been gone for
// a while.
func TestAnEmptyRoomWaitsForItsHostAndEndsWithoutThem(t *testing.T) {
	f := newFixture(t, nil)
	f.m.hostGoneAfter = time.Minute
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	f.attach(host.ID)

	f.advance(3 * time.Hour)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("an empty room closed under its connected host: %v", err)
	}
	f.dropOut(room.ID, host.ID)
	f.advance(30 * time.Second)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("the room closed before its host had been gone a while: %v", err)
	}
	f.advance(31 * time.Second)
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("an empty room whose host left did not close: %v", err)
	}
}

// A room playing to nobody connected keeps playing: the server is the room.
// One paused with nobody connected is one everybody walked away from, and
// closes after the idle window.
func TestARoomPlaysOnWithNobodyConnectedButNotPausedForEver(t *testing.T) {
	f := newFixture(t, nil)
	f.m.idleAfter = time.Minute
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	song := f.track("song", 3_600_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, song.ID)
	f.dropOut(room.ID, host.ID)

	f.advance(30 * time.Minute)
	if snap, err := f.m.Get(room.ID); err != nil || snap.Current == nil {
		t.Fatalf("a room playing to nobody stopped: %v %+v", err, snap)
	}

	f.attach(host.ID)
	if _, err := f.m.Pause(room.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	f.dropOut(room.ID, host.ID)
	f.advance(59 * time.Second)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("a paused room closed early: %v", err)
	}
	f.advance(2 * time.Second)
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("a room paused with nobody here did not close: %v", err)
	}
}

// A room whose songs run out with its host connected waits for more; once the
// host is gone too, it ends.
func TestARoomThatRunsOutOfSongsEndsOnlyWithoutItsHost(t *testing.T) {
	f := newFixture(t, nil)
	f.m.hostGoneAfter = time.Minute
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, f.track("song", 30_000).ID)

	f.advance(31 * time.Second)
	f.advance(2 * time.Minute)
	if snap, err := f.m.Get(room.ID); err != nil || snap.Current != nil {
		t.Fatalf("after its one song the room = %+v, %v; want it open and quiet", snap, err)
	}
	f.dropOut(room.ID, host.ID)
	f.advance(61 * time.Second)
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("a room out of songs with its host gone did not close: %v", err)
	}
}

func TestPausedRoomPositionDoesNotAdvance(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	song := f.track("song", 30_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, song.ID)
	f.advance(5 * time.Second)
	if _, err := f.m.Pause(room.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(10 * time.Minute)
	state := f.get(room.ID)
	if state.Current == nil || !state.Current.Paused || state.Current.PositionMs != 5_000 {
		t.Fatalf("paused room moved: %+v", state.Current)
	}
	if _, err := f.m.Resume(room.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(2 * time.Second)
	state = f.get(room.ID)
	if state.Current == nil || state.Current.PositionMs != 7_000 {
		t.Fatalf("resumed room position = %+v", state.Current)
	}
}

func TestControlPolicyGovernsTransport(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsHost, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	track := f.track("only", 100_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, track.ID)

	if _, err := f.m.Pause(room.ID, "bob"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("follower pause under host control: %v", err)
	}
	if _, err := f.m.Pause(room.ID, host.ID); err != nil {
		t.Fatalf("host pause: %v", err)
	}

	// Under everyone-controls the same follower may.
	open := f.create("open", ControlsEveryone, "", guest("carol"))
	if _, err := f.m.Join(open.ID, guest("dave"), "", ""); err != nil {
		t.Fatal(err)
	}
	track2 := f.track("open song", 100_000)
	f.attach("carol")
	f.enqueue(open.ID, "carol", track2.ID)
	if _, err := f.m.Pause(open.ID, "dave"); err != nil {
		t.Fatalf("follower pause under open control: %v", err)
	}
}

func TestPauseResumeSeekAndSeekPastEnd(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	track := f.track("song", 100_000)
	other := f.track("other", 100_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, track.ID, other.ID)

	f.clock.Advance(10 * time.Second)
	snap, err := f.m.Pause(room.ID, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Current.Paused || snap.Current.PositionMs != 10_000 {
		t.Fatalf("paused view = %+v", snap.Current)
	}
	// Time passes while paused and the room does not move.
	f.clock.Advance(30 * time.Second)
	if got := f.get(room.ID).Current.PositionMs; got != 10_000 {
		t.Fatalf("position while paused = %d", got)
	}

	snap, err = f.m.Resume(room.ID, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current.Paused || snap.Current.PositionMs != 10_000 {
		t.Fatalf("resumed view = %+v", snap.Current)
	}
	f.clock.Advance(2 * time.Second)
	if got := f.get(room.ID).Current.PositionMs; got != 12_000 {
		t.Fatalf("position after resume = %d", got)
	}

	snap, err = f.m.Seek(room.ID, host.ID, 50_000)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current.PositionMs != 50_000 {
		t.Fatalf("seek view = %+v", snap.Current)
	}
	if _, err := f.m.Seek(room.ID, host.ID, -1); !errors.Is(err, ErrInvalidSeek) {
		t.Fatalf("negative seek: %v", err)
	}

	// Seeking to the end asks for the next song.
	snap, err = f.m.Seek(room.ID, host.ID, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current == nil || snap.Current.Item.TrackID != other.ID {
		t.Fatalf("seek past end = %+v", snap.Current)
	}
}

func TestVotesAndAutoSkip(t *testing.T) {
	f := newFixture(t, func(cfg *config.Config) {
		cfg.ListenTogether.SkipThreshold = 2.0
		cfg.ListenTogether.MinVotersForSkip = 2
		cfg.ListenTogether.VoterFractionForSkip = 1.0
	})
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	bad := f.track("bad", 100_000)
	good := f.track("good", 100_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, bad.ID, good.ID)

	snap, err := f.m.Vote(context.Background(), room.ID, host.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current == nil || snap.Current.MeanScore != 1 || snap.Current.Votes[host.ID] != 1 {
		t.Fatalf("vote view = %+v", snap.Current)
	}
	// One voter is not enough.
	if snap.Current.Item.TrackID != bad.ID {
		t.Fatal("one vote skipped the song")
	}

	if _, err := f.m.Vote(context.Background(), room.ID, "bob", 1); err != nil {
		t.Fatal(err)
	}
	// Two voters under the threshold: the song is dropped and the next one is
	// running in its place.
	snap = f.get(room.ID)
	if snap.Current == nil || snap.Current.Item.TrackID != good.ID || snap.Current.Paused {
		t.Fatalf("after auto-skip = %+v", snap.Current)
	}

	// A vote on nothing playing is refused.
	empty := f.create("empty", ControlsEveryone, "", guest("eve"))
	if _, err := f.m.Vote(context.Background(), empty.ID, "eve", 3); !errors.Is(err, ErrNoPlayback) {
		t.Fatalf("vote with nothing playing: %v", err)
	}
	// Votes are kept for stats.
	votes, err := f.db.TrackVotes(context.Background(), room.ID, bad.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(votes) != 2 {
		t.Fatalf("persisted votes = %d, want 2", len(votes))
	}
	if _, err := f.m.Vote(context.Background(), room.ID, host.ID, 9); !errors.Is(err, ErrInvalidVote) {
		t.Fatalf("bad score: %v", err)
	}
}

func TestQueueEditsAndOwnership(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	tracks := []*store.Track{
		f.track("t1", 1000), f.track("t2", 1000),
		f.track("t3", 1000), f.track("t4", 1000),
	}
	ids := []uuid.UUID{tracks[0].ID, tracks[1].ID, tracks[2].ID, tracks[3].ID}
	// An unknown track in a batch leaves the queue untouched.
	unknown := append([]uuid.UUID{uuid.New()}, ids[0])
	if _, err := f.m.EnqueueMany(context.Background(), room.ID, "bob", unknown); err == nil {
		t.Fatal("batch with an unknown track was accepted")
	}
	if len(f.get(room.ID).Queues["bob"]) != 0 {
		t.Fatal("failed batch changed the queue")
	}

	f.enqueue(room.ID, "bob", ids[0], ids[1], ids[2])
	snap := f.get(room.ID)
	bob := snap.Queues["bob"]
	if len(bob) != 3 {
		t.Fatalf("bob queue = %d", len(bob))
	}
	// Bob reorders his own queue.
	snap, err := f.m.Reorder(room.ID, "bob", []string{bob[2].ID, bob[0].ID, bob[1].ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Queues["bob"][0].ID; got != bob[2].ID {
		t.Fatalf("reorder left %s first", got)
	}
	// The host may edit bob's queue; bob may not edit the host's.
	f.enqueue(room.ID, host.ID, ids[3])
	hostItem := f.get(room.ID).Queues[host.ID][0]
	if _, err := f.m.Remove(room.ID, "bob", hostItem.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob removed the host's item: %v", err)
	}
	if _, err := f.m.Remove(room.ID, host.ID, hostItem.ID); err != nil {
		t.Fatalf("host remove: %v", err)
	}
	if _, err := f.m.Clear(room.ID, "bob", host.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob cleared the host's queue: %v", err)
	}
	if _, err := f.m.Clear(room.ID, host.ID, "bob"); err != nil {
		t.Fatalf("host clear: %v", err)
	}
	if len(f.get(room.ID).Queues["bob"]) != 0 {
		t.Fatal("clear left items behind")
	}
}

// The host leaving ends the room for everybody, and says why. Somebody only
// standing in for an owner who is away leaves like anybody else.
func TestTheHostLeavingEndsTheRoom(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach(host.ID)
	f.attach("bob")
	f.enqueue(room.ID, "bob", f.track("song", 100_000).ID)
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()

	if _, err := f.m.Leave(room.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("the room outlived its host leaving: %v", err)
	}
	closed := waitEvent(t, events, EventRoomClosed)
	if data, _ := closed.Data.(map[string]any); data["reason"] != "The host ended the room." {
		t.Fatalf("room_closed = %+v, want the reason", closed.Data)
	}

	// A stand-in: the owner is away, bob leads, and bob leaving is just bob.
	second := f.create("party two", ControlsEveryone, "", host)
	if _, err := f.m.Join(second.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.enqueue(second.ID, host.ID, f.track("long", 600_000).ID)
	f.dropOut(second.ID, host.ID)
	if snap := f.get(second.ID); snap.Host != "bob" {
		t.Fatalf("host while the owner is away = %s, want bob", snap.Host)
	}
	if _, err := f.m.Leave(second.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if snap, err := f.m.Get(second.ID); err != nil || memberOf(snap, host.ID) == nil {
		t.Fatalf("a stand-in leaving ended the owner's room: %v", err)
	}
}

func TestSupersedesJoinTakesOverTheMembership(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("browser-1"), "", ""); err != nil {
		t.Fatal(err)
	}
	track := f.track("song", 100_000)
	f.enqueue(room.ID, "browser-1", track.ID)

	id := uuid.New()
	account := Member{ID: id.String(), UserID: &id, Name: "someone"}
	snap, err := f.m.Join(room.ID, account, "", "browser-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ghost := snap.Queues["browser-1"]; ghost {
		t.Fatal("the guest membership survived")
	}
	if len(snap.Queues[account.ID]) != 1 {
		t.Fatalf("the account did not take the queue over: %+v", snap.Queues)
	}
}

// A guest who signs in mid-song keeps their queue, and a song of theirs that has
// played is gone from it: carried across under the old member id, it was never
// found again and came back round.
func TestASupersededQueueStillDrainsAsItPlays(t *testing.T) {
	f := newFixture(t, nil)
	guestMember := guest("browser-1")
	room := f.create("party", ControlsEveryone, "", guestMember)
	f.attach(guestMember.ID)
	first := f.track("first", 100_000)
	second := f.track("second", 100_000)
	f.enqueue(room.ID, guestMember.ID, first.ID)
	f.enqueue(room.ID, guestMember.ID, second.ID)
	f.tick()

	id := uuid.New()
	account := Member{ID: id.String(), UserID: &id, Name: "someone"}
	if _, err := f.m.Join(room.ID, account, "", guestMember.ID); err != nil {
		t.Fatal(err)
	}
	f.attach(account.ID)

	// The first song runs out and the room moves to the second.
	f.advance(101 * time.Second)
	snap := f.get(room.ID)
	if snap.Current == nil || snap.Current.Item.TrackID != second.ID {
		t.Fatalf("after the first song the room is on %+v, want the second", snap.Current)
	}
	for _, item := range snap.Queues[account.ID] {
		if item.TrackID == first.ID {
			t.Fatalf("the song that played is still queued: %+v", snap.Queues[account.ID])
		}
	}
}

func TestSeqCountsEveryEvent(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	track := f.track("song", 100_000)
	f.enqueue(room.ID, host.ID, track.ID)
	snap := f.get(room.ID)
	if snap.Seq == 0 {
		t.Fatal("snapshot seq is zero after events")
	}

	events, cancel := f.m.Subscribe()
	defer cancel()
	f.attach(host.ID)
	f.tick()
	event := waitEvent(t, events, EventPlayback)
	if event.Seq != f.get(room.ID).Seq {
		t.Fatalf("event seq %d, snapshot seq %d", event.Seq, f.get(room.ID).Seq)
	}
}

// A connection follows one room: a subscription to it never carries another
// room's events, so a neighbour's heartbeat cannot fill its buffer and cost it
// one of its own.
func TestSubscribeRoomDeliversOnlyItsRoom(t *testing.T) {
	f := newFixture(t, nil)
	one := f.create("one", ControlsEveryone, "", guest("a"))
	two := f.create("two", ControlsEveryone, "", guest("b"))

	events, cancel := f.m.SubscribeRoom(one.ID)
	defer cancel()

	// Activity in the other room must not reach this subscription at all.
	f.enqueue(two.ID, "b", f.track("b-song", 60_000).ID)
	select {
	case event := <-events:
		t.Fatalf("a subscription to %s received room %s's %s", one.ID, event.RoomID, event.Type)
	case <-time.After(50 * time.Millisecond):
	}

	f.enqueue(one.ID, "a", f.track("a-song", 60_000).ID)
	event := waitEvent(t, events, EventQueueUpdated)
	if event.RoomID != one.ID {
		t.Fatalf("event room = %s, want %s", event.RoomID, one.ID)
	}
}

// A paused room people are still using is not closed under them: a member's
// command puts the idle clock back even though nothing is playing or, as here,
// even though the room has been sitting on a paused song for the whole window.
func TestAPausedRoomPeopleAreUsingIsNotIdle(t *testing.T) {
	f := newFixture(t, nil)
	f.m.idleAfter = time.Minute
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	song := f.track("song", 600_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, song.ID)
	if _, err := f.m.Pause(room.ID, host.ID); err != nil {
		t.Fatal(err)
	}

	more := f.track("more", 600_000)
	for range 4 {
		f.advance(50 * time.Second)
		f.enqueue(room.ID, host.ID, more.ID)
	}
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("a room people are still using closed as idle: %v", err)
	}
}

// A connection closing is not a leave: the member is away once the grace has
// passed with no connection of theirs, and here again when one opens. A second
// tab keeps them here.
func TestLosingEveryConnectionMakesAMemberAway(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	away := func() bool {
		member := memberOf(f.get(room.ID), "bob")
		return member != nil && member.Away
	}

	f.m.Connect("bob", "")
	f.m.Connect("bob", "")
	f.m.Disconnect("bob")
	time.Sleep(50 * time.Millisecond)
	if away() {
		t.Fatal("one of two connections closing made the member away")
	}
	f.dropOut(room.ID, "bob")
	if !away() {
		t.Fatal("losing every connection did not make the member away")
	}
	if memberOf(f.get(room.ID), "bob") == nil {
		t.Fatal("losing every connection took the member out")
	}
	f.attach("bob")
	if away() {
		t.Fatal("the member's connection came back and they are still away")
	}
}

// A queued row carries the artist's name beside the id: the list shows the
// name under the title, and only the id can open the artist's page.
func TestAQueuedItemCarriesTheArtistNames(t *testing.T) {
	f := newFixture(t, nil)
	track := f.track("Xtal", 200_000)
	if err := f.db.SetTrackArtists(context.Background(), track.ID, []string{"Aphex Twin"}); err != nil {
		t.Fatalf("SetTrackArtists: %v", err)
	}
	room := f.create("room", ControlsEveryone, "", guest("kyle"))
	state := f.enqueue(room.ID, "kyle", track.ID)

	items := state.Queues["kyle"]
	if len(items) != 1 {
		t.Fatalf("queued %d items, want 1", len(items))
	}
	got := items[0]
	if len(got.Artists) != 1 || got.Artists[0] != "Aphex Twin" {
		t.Errorf("artists = %v, want [Aphex Twin]", got.Artists)
	}
	if len(got.ArtistIDs) != 1 {
		t.Errorf("artistIds = %v, want the id the menu opens", got.ArtistIDs)
	}
}

// Queueing in the middle of a song must not put the fresh songs in front of
// the song on, and when it ends the room owes the member who has not had a
// turn their turn first. This is the reported "two of my songs before my
// friend's" bug: a mid-song rebuild used to slot the new songs around the
// in-flight song, so after it ended one member played twice in a row.
func TestQueueingMidSongKeepsTheOrderFairAndAhead(t *testing.T) {
	f := newFixture(t, nil)
	kyle := guest("kyle")
	room := f.create("party", ControlsEveryone, "", kyle)
	if _, err := f.m.Join(room.ID, guest("sage"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach(kyle.ID)
	sageSong := f.track("sage song", 60_000)
	first := f.track("window", 10_000)
	second := f.track("on your mind", 10_000)
	sageMore := f.track("magic", 10_000)

	// Sage queues while Kyle has nothing queued: the room starts on it.
	f.enqueue(room.ID, "sage", sageSong.ID)
	if state := f.get(room.ID); state.Current == nil || state.Current.Item.Title != "sage song" {
		t.Fatalf("the room did not start on sage's song: %+v", state.Current)
	}

	// Kyle queues mid-song; sage queues another behind his.
	f.enqueue(room.ID, "kyle", first.ID, second.ID)
	f.enqueue(room.ID, "sage", sageMore.ID)

	state := f.get(room.ID)
	for _, item := range state.MasterQueue {
		if item.ID == state.Current.Item.ID {
			t.Fatalf("the song on is in the order: %+v", state.MasterQueue)
		}
	}
	want := []string{"window", "magic", "on your mind"}
	if len(state.MasterQueue) != len(want) {
		t.Fatalf("order = %+v, want %v", state.MasterQueue, want)
	}
	for i, title := range want {
		if state.MasterQueue[i].Title != title {
			t.Fatalf("order = %+v, want %q at %d", state.MasterQueue, title, i)
		}
	}

	// And when the song on ends: window, then magic — never two of one
	// member's back to back.
	f.advance(61 * time.Second)
	if state := f.get(room.ID); state.Current == nil || state.Current.Item.Title != "window" {
		t.Fatalf("after the song on: %+v", state.Current)
	}
	f.advance(11 * time.Second)
	if state := f.get(room.ID); state.Current == nil || state.Current.Item.Title != "magic" {
		t.Fatalf("second song = %+v, want sage's turn", state.Current)
	}
}

// blockingStore holds every Track read until it is released, so a test can keep
// one enqueue inside the store and watch what the manager's own lock does while
// it is there. Everything else delegates to the real store.
type blockingStore struct {
	Store
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStore) Track(ctx context.Context, id uuid.UUID) (*store.Track, error) {
	s.entered <- struct{}{}
	<-s.release
	return s.Store.Track(ctx, id)
}

// TestEnqueueDoesNotBlockOtherRoomsOnTheStore pins the critical-section fix: a
// store read held under the manager's mutex is every room waiting on it, so an
// enqueue that is inside the store must not stop another room from answering.
func TestEnqueueDoesNotBlockOtherRoomsOnTheStore(t *testing.T) {
	f := newFixture(t, nil)
	track := f.track("held", 10_000)

	blocked := &blockingStore{
		Store:   f.m.store,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	m := NewManager(f.cfg, blocked, slog.New(slog.DiscardHandler))
	m.SetClock(newManualClock())
	t.Cleanup(m.Close)

	room, err := m.Create("room", ControlsEveryone, "", guest("host"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := m.EnqueueMany(context.Background(), room.ID, "host", []uuid.UUID{track.ID})
		done <- err
	}()
	<-blocked.entered // the enqueue is inside the store now

	answered := make(chan struct{}, 1)
	go func() {
		if _, err := m.Get(room.ID); err != nil {
			t.Errorf("get: %v", err)
		}
		answered <- struct{}{}
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		close(blocked.release)
		t.Fatal("a room read stalled behind an enqueue's store read")
	}

	close(blocked.release)
	if err := <-done; err != nil {
		t.Fatalf("enqueue: %v", err)
	}
}

// A room without a password is open to anybody; one with a password only to its
// members; one that has closed has nothing left to hide.
func TestOpenToFollowsThePasswordAndTheMembership(t *testing.T) {
	f := newFixture(t, nil)
	open := f.create("open", ControlsEveryone, "", guest("host-a"))
	locked := f.create("locked", ControlsEveryone, "sesame", guest("host-b"))

	if !f.m.OpenTo(open.ID, "") || !f.m.OpenTo(open.ID, "stranger") {
		t.Error("a room without a password is not open to everybody")
	}
	if f.m.OpenTo(locked.ID, "") || f.m.OpenTo(locked.ID, "stranger") {
		t.Error("a password room is open to somebody it did not let in")
	}
	if !f.m.OpenTo(locked.ID, "host-b") {
		t.Error("a password room is closed to its own host")
	}
	if _, err := f.m.Join(locked.ID, guest("friend"), "sesame", ""); err != nil {
		t.Fatal(err)
	}
	if !f.m.OpenTo(locked.ID, "friend") {
		t.Error("a member who gave the password is still kept out")
	}
	if !f.m.OpenTo("no-such-room", "") {
		t.Error("a room that is gone hides its closing from the sockets that followed it")
	}
}

// What an outsider sees of a password room: enough to find it and knock.
func TestARedactedSnapshotKeepsOnlyWhatFindsTheRoom(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("locked", ControlsHost, "sesame", guest("host"))
	f.enqueue(room.ID, "host", f.track("song", 60_000).ID)
	full := f.get(room.ID)
	redacted := full.Redacted()
	if redacted.ID != full.ID || redacted.Name != "locked" || redacted.MemberCount != 1 || !redacted.HasPassword {
		t.Errorf("redacted = %+v, lost what finds the room", redacted)
	}
	if redacted.Host != "" || len(redacted.Members) != 0 || len(redacted.Queues) != 0 || len(redacted.MasterQueue) != 0 || redacted.Current != nil {
		t.Errorf("redacted = %+v, still says who is in it or what it plays", redacted)
	}
	if redacted.Members == nil || redacted.Queues == nil || redacted.MasterQueue == nil {
		t.Error("redacted lists must be empty, not null: clients read them as lists")
	}
}

// The host can change the room's rules while it is running, and nobody else can.
func TestHostChangesTheRoomsSettings(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()

	hostOnly := ControlsHost
	if _, err := f.m.UpdateSettings(room.ID, "bob", Settings{Controls: &hostOnly}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member changed the room's rules: err = %v", err)
	}
	wrong := Controls("anyone")
	if _, err := f.m.UpdateSettings(room.ID, host.ID, Settings{Controls: &wrong}); !errors.Is(err, ErrInvalidControl) {
		t.Fatalf("an unknown policy was taken: err = %v", err)
	}

	on := true
	snap, err := f.m.UpdateSettings(room.ID, host.ID, Settings{Controls: &hostOnly, AutoSkip: &on})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Controls != ControlsHost || !snap.AutoSkip {
		t.Fatalf("settings after the change = %q auto-skip %v", snap.Controls, snap.AutoSkip)
	}
	// The members hear it as it happens, with both settings in it.
	heard := false
	for !heard {
		select {
		case event := <-events:
			if event.Type != EventRoomUpdated {
				continue
			}
			data, _ := event.Data.(map[string]any)
			if data["controls"] != ControlsHost || data["autoSkip"] != true {
				t.Fatalf("room_updated carried %+v", data)
			}
			heard = true
		case <-time.After(2 * time.Second):
			t.Fatal("no room_updated event was published")
		}
	}

	// The policy bites at once: bob may no longer drive.
	song := f.track("song", 100_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, song.ID)
	if _, err := f.m.Pause(room.ID, "bob"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob paused a host-controlled room: err = %v", err)
	}
	// A field left out is left alone.
	everyone := ControlsEveryone
	snap, err = f.m.UpdateSettings(room.ID, host.ID, Settings{Controls: &everyone})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Controls != ControlsEveryone || !snap.AutoSkip {
		t.Fatalf("a partial change touched the rest: %q auto-skip %v", snap.Controls, snap.AutoSkip)
	}
}

// Saved ratings skip a song only when the host has turned that on; a vote a
// member presses always counts.
func TestSavedRatingsSkipOnlyWhenTheRoomAllowsIt(t *testing.T) {
	f := newFixture(t, func(cfg *config.Config) {
		cfg.ListenTogether.SkipThreshold = 2.0
		cfg.ListenTogether.MinVotersForSkip = 2
		cfg.ListenTogether.VoterFractionForSkip = 1.0
	})
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	bad := f.track("bad", 100_000)
	worse := f.track("worse", 100_000)
	good := f.track("good", 100_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, bad.ID, worse.ID, good.ID)

	// Both members' saved ratings are low, and a client claiming auto-skip does
	// not make it so: the room has it off.
	for _, member := range []string{host.ID, "bob"} {
		if _, err := f.m.Vote(context.Background(), room.ID, member, 1, true); err != nil {
			t.Fatal(err)
		}
	}
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != bad.ID {
		t.Fatalf("saved ratings skipped a song in a room that has auto-skip off: %+v", snap.Current)
	}
	// A pressed vote still skips.
	if _, err := f.m.Vote(context.Background(), room.ID, "bob", 1); err != nil {
		t.Fatal(err)
	}
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != worse.ID {
		t.Fatalf("a pressed vote did not skip: %+v", snap.Current)
	}

	// The host turns it on: now the saved ratings do, whatever the client says.
	on := true
	if _, err := f.m.UpdateSettings(room.ID, host.ID, Settings{AutoSkip: &on}); err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{host.ID, "bob"} {
		if _, err := f.m.Vote(context.Background(), room.ID, member, 1, false); err != nil {
			t.Fatal(err)
		}
	}
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != good.ID {
		t.Fatalf("saved ratings did not skip with auto-skip on: %+v", snap.Current)
	}
}

// A song no member's client could fetch is not sat through: the room moves on
// once everybody in it has said so, and not before.
func TestRoomMovesPastASongNobodyCanPlay(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsHost, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	broken := f.track("broken", 200_000)
	fine := f.track("fine", 200_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, broken.ID, fine.ID)
	itemID := f.get(room.ID).Current.Item.ID

	// One member failing leaves the song with the other, who may be hearing it.
	// It works under host-controls too: this is not a skip, and bob is not
	// driving anything.
	snap, err := f.m.Unplayable(room.ID, "bob", itemID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current == nil || snap.Current.Item.TrackID != broken.ID {
		t.Fatalf("one member's failure took the song from the room: %+v", snap.Current)
	}
	// Saying it twice is still one member.
	if snap, _ = f.m.Unplayable(room.ID, "bob", itemID); snap.Current.Item.TrackID != broken.ID {
		t.Fatal("one member reporting twice moved the room on")
	}
	// A report about a song the room is not on changes nothing.
	if snap, err = f.m.Unplayable(room.ID, host.ID, "some-other-item"); err != nil || snap.Current.Item.TrackID != broken.ID {
		t.Fatalf("a stale report moved the room: %+v, err = %v", snap.Current, err)
	}
	// Everybody: the next song is on, from its start.
	snap, err = f.m.Unplayable(room.ID, host.ID, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Current == nil || snap.Current.Item.TrackID != fine.ID || !snap.Current.Started {
		t.Fatalf("the room did not move past a song nobody can play: %+v", snap.Current)
	}
	// And the reports were that song's: the new one starts with none.
	if snap, _ = f.m.Unplayable(room.ID, "bob", snap.Current.Item.ID); snap.Current.Item.TrackID != fine.ID {
		t.Fatal("the last song's reports counted against the next one")
	}
	// Somebody outside the room has no say.
	if _, err := f.m.Unplayable(room.ID, "stranger", itemID); !errors.Is(err, ErrMemberNotFound) {
		t.Fatalf("a stranger's report was taken: err = %v", err)
	}
}

// The member who could play it leaving is what makes the song nobody's.
func TestRoomMovesOnWhenTheOnlyMemberWhoCouldPlayLeaves(t *testing.T) {
	f := newFixture(t, nil)
	host := guest("host-1")
	room := f.create("party", ControlsEveryone, "", host)
	if _, err := f.m.Join(room.ID, guest("bob"), "", ""); err != nil {
		t.Fatal(err)
	}
	broken := f.track("broken", 200_000)
	fine := f.track("fine", 200_000)
	f.attach(host.ID)
	f.enqueue(room.ID, host.ID, broken.ID, fine.ID)
	itemID := f.get(room.ID).Current.Item.ID
	if _, err := f.m.Unplayable(room.ID, host.ID, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Leave(room.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Second)
	f.m.tick(f.m.NowMs())
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != fine.ID {
		t.Fatalf("the room stayed on a song its only member cannot play: %+v", snap.Current)
	}
}

// dropOut closes a member's only socket and waits out the grace: what a phone
// does when it lets go of its connection behind the lock screen.
func (f *fixture) dropOut(roomID, memberID string) {
	f.t.Helper()
	// Every connection of theirs goes, however many the test opened.
	f.m.Connect(memberID, "")
	for {
		f.m.mu.Lock()
		open := f.m.connections[memberID]
		f.m.unlock()
		if open == 0 {
			break
		}
		f.m.Disconnect(memberID)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.m.mu.Lock()
		_, pending := f.m.leaving[memberID]
		f.m.unlock()
		if !pending {
			// The server beats every second; one beat here starts the clocks
			// a test then moves in larger steps.
			f.tick()
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	f.t.Fatalf("the grace for %s never ran out", memberID)
}

func memberOf(snapshot *Snapshot, id string) *Member {
	for i := range snapshot.Members {
		if snapshot.Members[i].ID == id {
			return &snapshot.Members[i]
		}
	}
	return nil
}

// A phone that drops its connection behind the lock screen is still somebody
// listening, and what they queued is still the room's to play.
func TestAMemberWhoDropsOutKeepsTheirQueuedSongs(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	first, second := f.track("first", 100_000), f.track("second", 100_000)
	f.enqueue(room.ID, "mum", first.ID, second.ID)

	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()
	f.dropOut(room.ID, "mum")

	updated := waitEvent(t, events, EventMemberUpdated)
	if member, _ := updated.Data.(map[string]any)["member"].(Member); member.ID != "mum" || !member.Away {
		t.Fatalf("member_updated = %+v, want mum away", updated.Data)
	}
	snap := f.get(room.ID)
	mum := memberOf(snap, "mum")
	if mum == nil || !mum.Away {
		t.Fatalf("mum after dropping out = %+v, want an away member", mum)
	}
	if len(snap.Queues["mum"]) != 2 {
		t.Fatalf("mum's queue = %d songs, want both kept", len(snap.Queues["mum"]))
	}
	if snap.Current == nil || snap.Current.Item.TrackID != first.ID {
		t.Fatalf("current = %+v, want her first song still on", snap.Current)
	}
	if len(snap.MasterQueue) != 1 || snap.MasterQueue[0].TrackID != second.ID {
		t.Fatalf("order = %+v, want her second song still to come", snap.MasterQueue)
	}

	// Her songs keep their turns while she is away.
	f.advance(101 * time.Second)
	snap = f.get(room.ID)
	if snap.Current == nil || snap.Current.Item.TrackID != second.ID {
		t.Fatalf("current = %+v, want her second song", snap.Current)
	}

	// And she is simply back when her phone reconnects.
	f.attach("mum")
	snap = f.get(room.ID)
	if mum := memberOf(snap, "mum"); mum == nil || mum.Away {
		t.Fatalf("mum after reconnecting = %+v, want her here", mum)
	}
	if len(snap.Queues["mum"]) != 1 {
		t.Fatalf("mum's queue after reconnecting = %d, want the song that is on", len(snap.Queues["mum"]))
	}
}

// Somebody with nothing queued who drops out is greyed out, not gone.
func TestAMemberWhoDropsOutWithNothingQueuedIsAway(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.dropOut(room.ID, "mum")
	if mum := memberOf(f.get(room.ID), "mum"); mum == nil || !mum.Away {
		t.Fatalf("mum after dropping out = %+v, want her away", mum)
	}
}

// An away member stays in the room after their songs have played: they are
// coming back.
func TestAnAwayMemberStaysAfterTheirSongsHavePlayed(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, Member{ID: "mum", Name: "mum", Keep: KeepLeave}, "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.enqueue(room.ID, "mum", f.track("only", 100_000).ID)
	f.dropOut(room.ID, "mum")
	f.advance(101 * time.Second)
	snap := f.get(room.ID)
	if mum := memberOf(snap, "mum"); mum == nil || !mum.Away {
		t.Fatalf("mum after her song = %+v, want her still here, away", mum)
	}
	if snap.Current != nil {
		t.Fatalf("current = %+v, want nothing on", snap.Current)
	}
}

// The host can kick somebody who is away. Their queued songs go with them; the
// song that is on is the room's and plays to its end.
func TestTheHostKicksAnAwayMember(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	for _, id := range []string{"mum", "dad"} {
		if _, err := f.m.Join(room.ID, guest(id), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f.attach("kyle")
	f.attach("dad")
	on, later := f.track("on", 100_000), f.track("later", 100_000)
	f.enqueue(room.ID, "mum", on.ID, later.ID)

	f.dropOut(room.ID, "mum")
	if _, err := f.m.Kick(room.ID, "dad", "mum"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member who is not the host kicking somebody: %v", err)
	}
	if _, err := f.m.Kick(room.ID, "kyle", "nobody"); !errors.Is(err, ErrNoSuchMember) {
		t.Fatalf("kicking a stranger: %v", err)
	}
	if _, err := f.m.Kick(room.ID, "kyle", "kyle"); !errors.Is(err, ErrKickSelf) {
		t.Fatalf("the host kicking themselves: %v", err)
	}

	f.advance(10 * time.Second)
	snap, err := f.m.Kick(room.ID, "kyle", "mum")
	if err != nil {
		t.Fatal(err)
	}
	if memberOf(snap, "mum") != nil {
		t.Fatal("the dropped member is still in the room")
	}
	if len(snap.MasterQueue) != 0 {
		t.Fatalf("order = %+v, want her queued song gone", snap.MasterQueue)
	}
	if snap.Current == nil || snap.Current.Item.TrackID != on.ID {
		t.Fatalf("current = %+v, want the song that was on left playing", snap.Current)
	}
	if position := snap.Current.PositionMs + snap.ServerNowMs - snap.Current.AtMs; position < 10_000 {
		t.Fatalf("the song on restarted: position %dms", position)
	}
	// It plays out, and the room goes quiet rather than tripping over a song
	// whose owner is gone.
	f.advance(91 * time.Second)
	if current := f.get(room.ID).Current; current != nil {
		t.Fatalf("current = %+v, want nothing on", current)
	}
}

// A room led by somebody who is not here is a room nobody can drive.
func TestAnAwayHostHandsTheRoomOverAndTakesItBack(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsHost, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("mum")
	f.enqueue(room.ID, "kyle", f.track("song", 100_000).ID)
	f.dropOut(room.ID, "kyle")

	snap := f.get(room.ID)
	if snap.Host != "mum" {
		t.Fatalf("host while the owner is away = %s, want mum", snap.Host)
	}
	if _, err := f.m.Pause(room.ID, "mum"); err != nil {
		t.Fatalf("the stand-in host could not pause: %v", err)
	}
	f.attach("kyle")
	if host := f.get(room.ID).Host; host != "kyle" {
		t.Fatalf("host once the owner is back = %s, want kyle", host)
	}
}

// Somebody away cannot vote and has not said whether they can play the song,
// so neither question waits for them.
func TestAnAwayMemberIsNotCountedAmongThePeopleHere(t *testing.T) {
	f := newFixture(t, func(cfg *config.Config) {
		cfg.ListenTogether.MinVotersForSkip = 1
		cfg.ListenTogether.VoterFractionForSkip = 1
	})
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	bad, next, last := f.track("bad", 100_000), f.track("next", 100_000), f.track("last", 100_000)
	f.enqueue(room.ID, "mum", bad.ID, next.ID, last.ID)
	f.dropOut(room.ID, "mum")

	if _, err := f.m.Vote(context.Background(), room.ID, "kyle", 0.5); err != nil {
		t.Fatal(err)
	}
	snap := f.get(room.ID)
	if snap.Current == nil || snap.Current.Item.TrackID != next.ID {
		t.Fatalf("current = %+v, want the vote of everybody here to have skipped", snap.Current)
	}
	if _, err := f.m.Unplayable(room.ID, "kyle", snap.Current.Item.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	snap = f.get(room.ID)
	if snap.Current == nil || snap.Current.Item.TrackID != last.ID {
		t.Fatalf("current = %+v, want the room past a song nobody here can play", snap.Current)
	}
}

// A road trip: everybody's phone loses the network, and the room plays its
// songs on regardless. Only when they have run out with the host still gone
// does it end.
func TestARoomOfOnlyAwayMembersPlaysItsSongsOut(t *testing.T) {
	f := newFixture(t, nil)
	f.m.hostGoneAfter = time.Minute
	room := f.create("car", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, Member{ID: "mate", Name: "mate", Keep: KeepLeave}, "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.attach("mate")
	f.enqueue(room.ID, "kyle", f.track("one", 100_000).ID, f.track("two", 100_000).ID)
	f.enqueue(room.ID, "mate", f.track("three", 100_000).ID)
	f.dropOut(room.ID, "kyle")
	f.dropOut(room.ID, "mate")

	f.play(150 * time.Second)
	snap, err := f.m.Get(room.ID)
	if err != nil || snap.Current == nil {
		t.Fatalf("the room stopped with everybody offline: %v %+v", err, snap)
	}
	f.play(200 * time.Second)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("the room ended the moment its songs did: %v", err)
	}
	f.play(61 * time.Second)
	if snap, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("a room out of songs with its host gone stayed open: %v current=%+v", err, snap.Current)
	}
}

// What kind of gathering a room is decides how the people in it start out.
func TestARoomsModeSettlesWhereItsMembersAreAndWhatBecomesOfTheirSongs(t *testing.T) {
	f := newFixture(t, nil)
	for _, tc := range []struct {
		mode                  Mode
		hostPlace, guestPlace Place
		hostKeep, guestKeep   Keep
	}{
		{ModeSpeaker, PlaceHere, PlaceHere, KeepLeave, KeepLeave},
		// Songs wait through a dropped connection wherever somebody is, and go
		// when they leave.
		{ModeRemote, PlaceRemote, PlaceRemote, KeepLeave, KeepLeave},
		// A hybrid room asks, so a member has no place until they answer.
		{"", PlaceHere, "", KeepLeave, KeepLeave},
	} {
		room, err := f.m.CreateRoom(CreateOptions{Name: "r", Mode: tc.mode}, guest("host"))
		if err != nil {
			t.Fatal(err)
		}
		if tc.mode == "" && room.Mode != ModeHybrid {
			t.Fatalf("default mode = %q, want hybrid", room.Mode)
		}
		snap, err := f.m.Join(room.ID, guest("mum"), "", "")
		if err != nil {
			t.Fatal(err)
		}
		host, mum := memberOf(snap, "host"), memberOf(snap, "mum")
		if host.Place != tc.hostPlace || host.Keep != tc.hostKeep {
			t.Errorf("%q host = %q/%q, want %q/%q", room.Mode, host.Place, host.Keep, tc.hostPlace, tc.hostKeep)
		}
		if mum.Place != tc.guestPlace || mum.Keep != tc.guestKeep {
			t.Errorf("%q member = %q/%q, want %q/%q", room.Mode, mum.Place, mum.Keep, tc.guestPlace, tc.guestKeep)
		}
	}
	if _, err := f.m.CreateRoom(CreateOptions{Mode: "party"}, guest("host")); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("an unknown mode: %v", err)
	}
}

// A member says where they are, and that answers what to do with their songs
// unless they say that too. A re-join does not forget either.
func TestAMemberSaysWhereTheyAreAndWhatToDoWithTheirSongs(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()

	here := PlaceHere
	snap, err := f.m.UpdateMember(room.ID, "mum", MemberSettings{Place: &here})
	if err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum.Place != PlaceHere || mum.Keep != KeepLeave {
		t.Fatalf("mum = %q/%q, want here/leave", mum.Place, mum.Keep)
	}
	updated := waitEvent(t, events, EventMemberUpdated)
	if member, _ := updated.Data.(map[string]any)["member"].(Member); member.Place != PlaceHere {
		t.Fatalf("member_updated = %+v", updated.Data)
	}
	always := KeepAlways
	if snap, err = f.m.UpdateMember(room.ID, "mum", MemberSettings{Keep: &always}); err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum.Place != PlaceHere || mum.Keep != KeepAlways {
		t.Fatalf("mum = %q/%q, want here/always", mum.Place, mum.Keep)
	}
	// Coming back through a re-join, as a reconnecting page does.
	if snap, err = f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum.Place != PlaceHere || mum.Keep != KeepAlways {
		t.Fatalf("mum after a re-join = %q/%q, want what she said kept", mum.Place, mum.Keep)
	}
	// And a join can say it in one go.
	if snap, err = f.m.Join(room.ID, Member{ID: "dad", Name: "dad", Place: PlaceRemote}, "", ""); err != nil {
		t.Fatal(err)
	}
	if dad := memberOf(snap, "dad"); dad.Place != PlaceRemote || dad.Keep != KeepLeave {
		t.Fatalf("dad = %q/%q, want remote/leave", dad.Place, dad.Keep)
	}
	bad := Place("moon")
	if _, err := f.m.UpdateMember(room.ID, "mum", MemberSettings{Place: &bad}); !errors.Is(err, ErrInvalidPlace) {
		t.Fatalf("an unknown place: %v", err)
	}
	if _, err := f.m.UpdateMember(room.ID, "stranger", MemberSettings{Place: &here}); !errors.Is(err, ErrMemberNotFound) {
		t.Fatalf("a stranger's settings: %v", err)
	}
}

// Somebody listening from elsewhere who has been gone three minutes loses their
// waiting songs - not the one that is on - and stays in the room, away.
func TestAMemberOnBriefGoneForAFewMinutesLosesTheirSongs(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "far", Mode: ModeRemote}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	// Nobody starts on brief any more; it is a choice.
	mum := guest("mum")
	mum.Keep = KeepBrief
	if _, err := f.m.Join(room.ID, mum, "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	on, later := f.track("on", 600_000), f.track("later", 100_000)
	f.enqueue(room.ID, "mum", on.ID, later.ID)
	f.dropOut(room.ID, "mum")

	f.advance(2 * time.Minute)
	snap := f.get(room.ID)
	if memberOf(snap, "mum") == nil || len(snap.Queues["mum"]) != 2 {
		t.Fatalf("mum was dropped before her three minutes were up: %+v", snap.Members)
	}
	f.advance(61 * time.Second)
	snap = f.get(room.ID)
	// She stays, greyed: she may be in a tunnel. Her waiting songs are what go.
	if mum := memberOf(snap, "mum"); mum == nil || !mum.Away {
		t.Fatalf("mum after three minutes away = %+v, want her still in the room, away", mum)
	}
	if len(snap.MasterQueue) != 0 {
		t.Fatalf("order = %+v, want her waiting song gone", snap.MasterQueue)
	}
	if snap.Current == nil || snap.Current.Item.TrackID != on.ID {
		t.Fatalf("current = %+v, want the song that was on left playing", snap.Current)
	}
}

// Somebody in the room with the speaker is still at the party however long
// their phone has been asleep.
func TestAMemberWithTheSpeakerIsWaitedForAsLongAsItTakes(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "lounge", Mode: ModeSpeaker}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.enqueue(room.ID, "mum", f.track("on", 3_600_000).ID, f.track("later", 100_000).ID)
	f.dropOut(room.ID, "mum")
	f.advance(30 * time.Minute)
	snap := f.get(room.ID)
	if mum := memberOf(snap, "mum"); mum == nil || !mum.Away || len(snap.Queues["mum"]) != 2 {
		t.Fatalf("mum after half an hour away = %+v, want her and her songs kept", mum)
	}
	// Leave is her saying she has gone: the songs go at once.
	f.attach("mum")
	if _, err := f.m.Leave(room.ID, "mum"); err != nil {
		t.Fatal(err)
	}
	snap = f.get(room.ID)
	if memberOf(snap, "mum") != nil || len(snap.MasterQueue) != 0 {
		t.Fatalf("after Leave: members %+v order %+v, want her and her waiting song gone", snap.Members, snap.MasterQueue)
	}
	if snap.Current == nil {
		t.Fatal("leaving cut the song that was on")
	}
}

// "Hold my place": Leave takes the member out and leaves their songs.
func TestAMemberWhoAskedForTheirPlaceToBeHeldLeavesTheirSongsBehind(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	other := f.create("elsewhere", ControlsEveryone, "", guest("dad"))
	if _, err := f.m.Join(room.ID, Member{ID: "mum", Name: "mum", Keep: KeepAlways}, "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.attach("mum")
	f.enqueue(room.ID, "mum", f.track("on", 100_000).ID, f.track("later", 100_000).ID)

	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()
	snap, err := f.m.Leave(room.ID, "mum")
	if err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum == nil || !mum.Away || len(snap.Queues["mum"]) != 2 {
		t.Fatalf("mum after Leave = %+v, want her place held with both songs", mum)
	}
	left := waitEvent(t, events, EventMemberUpdated)
	if data := left.Data.(map[string]any); data["left"] != true {
		t.Fatalf("member_updated = %+v, want it to say she left", data)
	}
	// Her socket for some other room is not her coming back to this one.
	f.m.Connect("mum", other.ID)
	if mum := memberOf(f.get(room.ID), "mum"); mum == nil || !mum.Away {
		t.Fatalf("a socket for another room brought her back: %+v", mum)
	}
	// However long she is gone, the songs wait; joining again is her return.
	f.advance(10 * time.Minute)
	if mum := memberOf(f.get(room.ID), "mum"); mum == nil {
		t.Fatal("a held place was given up")
	}
	if snap, err = f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum.Away || mum.Keep != KeepAlways {
		t.Fatalf("mum after joining again = %+v, want her here with her setting", mum)
	}
	// With nothing queued there is no place to hold.
	if _, err := f.m.Clear(room.ID, "mum", "mum"); err != nil {
		t.Fatal(err)
	}
	f.advance(101 * time.Second)
	if _, err := f.m.Leave(room.ID, "mum"); err != nil {
		t.Fatal(err)
	}
	if memberOf(f.get(room.ID), "mum") != nil {
		t.Fatal("a member with nothing queued was held in the room")
	}
}

// The host can take anybody out, here or away, and the one taken out is told
// it was not their own doing.
func TestTheHostKicksAMemberWhoIsHere(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.attach("mum")
	f.enqueue(room.ID, "mum", f.track("on", 100_000).ID, f.track("later", 100_000).ID)
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()

	snap, err := f.m.Kick(room.ID, "kyle", "mum")
	if err != nil {
		t.Fatal(err)
	}
	if memberOf(snap, "mum") != nil || len(snap.MasterQueue) != 0 {
		t.Fatalf("after the kick: members %+v order %+v", snap.Members, snap.MasterQueue)
	}
	if snap.Current == nil {
		t.Fatal("the kick cut the song that was on")
	}
	left := waitEvent(t, events, EventMemberLeft)
	if data := left.Data.(map[string]any); data["memberId"] != "mum" || data["kicked"] != true || data["by"] != "kyle" {
		t.Fatalf("member_left = %+v, want it to say who kicked whom", data)
	}
	// Nothing stops them coming back.
	if _, err := f.m.Join(room.ID, guest("mum"), "", ""); err != nil {
		t.Fatalf("a kicked member could not join again: %v", err)
	}
}

// Changing a room to one answer for everybody moves the people already in it.
func TestChangingTheModeMovesThePeopleAlreadyInTheRoom(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("party", ControlsEveryone, "", guest("kyle"))
	if _, err := f.m.Join(room.ID, Member{ID: "mum", Name: "mum", Place: PlaceRemote}, "", ""); err != nil {
		t.Fatal(err)
	}
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()
	speaker := ModeSpeaker
	snap, err := f.m.UpdateSettings(room.ID, "kyle", Settings{Mode: &speaker})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Mode != ModeSpeaker {
		t.Fatalf("mode = %q", snap.Mode)
	}
	if mum := memberOf(snap, "mum"); mum.Place != PlaceHere || mum.Keep != KeepLeave {
		t.Fatalf("mum in a speaker room = %q/%q, want here/leave", mum.Place, mum.Keep)
	}
	if data := waitEvent(t, events, EventRoomUpdated).Data.(map[string]any); data["mode"] != ModeSpeaker {
		t.Fatalf("room_updated = %+v", data)
	}
	waitEvent(t, events, EventMemberUpdated)
	// Back to hybrid: nobody is moved, they have already said.
	hybrid := ModeHybrid
	if snap, err = f.m.UpdateSettings(room.ID, "kyle", Settings{Mode: &hybrid}); err != nil {
		t.Fatal(err)
	}
	if mum := memberOf(snap, "mum"); mum.Place != PlaceHere {
		t.Fatalf("mum after going hybrid = %q, want her left where she was", mum.Place)
	}
	if _, err := f.m.UpdateSettings(room.ID, "mum", Settings{Mode: &speaker}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member changing the mode: %v", err)
	}
}

// Somebody away for half a day has gone, whatever they asked for their songs:
// held places included.
func TestSomebodyAwayForHalfADayIsTakenOut(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "lounge", Mode: ModeSpeaker}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	mum := guest("mum")
	mum.Keep = KeepAlways
	if _, err := f.m.Join(room.ID, mum, "", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.enqueue(room.ID, "mum", f.track("later", 100_000).ID)
	f.m.Pause(room.ID, "kyle") //nolint:errcheck // nothing may be on yet
	f.dropOut(room.ID, "mum")

	f.advance(11*time.Hour + 59*time.Minute)
	if mum := memberOf(f.get(room.ID), "mum"); mum == nil || !mum.Away {
		t.Fatalf("mum before twelve hours = %+v, want her kept, away", mum)
	}
	f.advance(2 * time.Minute)
	snap := f.get(room.ID)
	if memberOf(snap, "mum") != nil || len(snap.Queues["mum"]) != 0 {
		t.Fatalf("mum after twelve hours away is still in the room: %+v", snap.Members)
	}
}

// A room nobody is connected to closes after six hours, songs or no songs: its
// clock stopped with the last listener, so it would never run out of them.
func TestARoomNobodyIsInClosesAfterSixHours(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "Squiddy Squad"}, guest("bot"))
	if err != nil {
		t.Fatal(err)
	}
	f.attach("bot")
	f.enqueue(room.ID, "bot", f.track("one", 200_000).ID, f.track("two", 200_000).ID)
	f.advance(time.Second)
	f.dropOut(room.ID, "bot")

	f.advance(5*time.Hour + 59*time.Minute)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("the room closed before six hours: %v", err)
	}
	f.advance(2 * time.Minute)
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("the room after six hours with nobody in it: %v, want it closed", err)
	}
}

// Somebody coming back puts the six hours back.
func TestARoomSomebodyCameBackToStaysOpen(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "lounge"}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	// A song longer than the test, so the room never runs out of them.
	f.enqueue(room.ID, "kyle", f.track("one", 86_400_000).ID)
	f.advance(time.Second)
	f.dropOut(room.ID, "kyle")
	f.advance(5 * time.Hour)
	f.attach("kyle")
	f.advance(time.Second)
	f.dropOut(room.ID, "kyle")
	f.advance(5 * time.Hour)
	if _, err := f.m.Get(room.ID); err != nil {
		t.Fatalf("a room somebody came back to closed on the first absence's clock: %v", err)
	}
}

// The host may end the room for everybody; nobody else may, and a stand-in
// leading while the owner is away may not either.
func TestTheHostCanEndTheRoom(t *testing.T) {
	f := newFixture(t, nil)
	room, err := f.m.CreateRoom(CreateOptions{Name: "lounge"}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"mum", "sam"} {
		if _, err := f.m.Join(room.ID, guest(id), "", ""); err != nil {
			t.Fatal(err)
		}
		f.attach(id)
	}
	f.attach("kyle")
	if err := f.m.End(room.ID, "mum"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a member ending the room = %v, want forbidden", err)
	}
	f.dropOut(room.ID, "kyle")
	if snap := f.get(room.ID); snap.Host == "kyle" {
		t.Fatalf("the host is still kyle while he is away")
	}
	standIn := f.get(room.ID).Host
	if err := f.m.End(room.ID, standIn); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a stand-in ending the owner's room = %v, want forbidden", err)
	}
	events, cancel := f.m.SubscribeRoom(room.ID)
	defer cancel()
	// The owner may, from wherever they are.
	if err := f.m.End(room.ID, "kyle"); err != nil {
		t.Fatalf("the owner ending the room: %v", err)
	}
	if _, err := f.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("the room after its host ended it: %v", err)
	}
	if ev := waitEvent(t, events, EventRoomClosed); ev.Data == nil {
		t.Fatal("the room_closed event carries no reason")
	}
}

// A restart is not the end of a room: the manager that closes saves its rooms,
// and the one that starts brings them back - same id, members, queues and the
// song on where it was - with everybody away until they reconnect.
func TestRoomsSurviveARestart(t *testing.T) {
	f := newFixture(t, nil)
	path := filepath.Join(t.TempDir(), "rooms.json")
	if err := f.m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	room, err := f.m.CreateRoom(CreateOptions{Name: "meow", Mode: ModeHybrid, Password: "pw"}, guest("kyle"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Join(room.ID, guest("lain"), "pw", ""); err != nil {
		t.Fatal(err)
	}
	f.attach("kyle")
	f.attach("lain")
	on, next := f.track("on", 300_000), f.track("next", 200_000)
	f.enqueue(room.ID, "lain", on.ID, next.ID)
	f.play(90 * time.Second)
	before := f.get(room.ID)
	if before.Current == nil || before.Current.Item.TrackID != on.ID {
		t.Fatalf("before the restart nothing is on: %+v", before.Current)
	}
	f.m.Close()

	// The next server, a while later.
	g := newFixture(t, nil)
	g.clock.Advance(f.clock.Now().Sub(g.clock.Now()) + 20*time.Second)
	if err := g.m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	after := g.get(room.ID)
	if after.Name != "meow" || !after.HasPassword || after.Host != "kyle" || len(after.Members) != 2 {
		t.Fatalf("the room came back as %+v", after)
	}
	for _, member := range after.Members {
		if !member.Away {
			t.Fatalf("%s came back as here before reconnecting", member.ID)
		}
	}
	if after.Current == nil || after.Current.Item.TrackID != on.ID {
		t.Fatalf("the song on came back as %+v", after.Current)
	}
	// Where it was when the server stopped, not twenty seconds on.
	if got, want := after.Current.PositionMs, before.Current.PositionMs; got < want-1000 || got > want+1000 {
		t.Fatalf("the song came back at %dms, want about %dms", got, want)
	}
	if len(after.MasterQueue) != 1 || after.MasterQueue[0].TrackID != next.ID {
		t.Fatalf("the order came back as %+v", after.MasterQueue)
	}
	if _, err := g.m.Join(room.ID, guest("sam"), "wrong", ""); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("the password did not come back: %v", err)
	}
	// Reconnecting is being here again.
	g.attach("lain")
	if lain := memberOf(g.get(room.ID), "lain"); lain == nil || lain.Away {
		t.Fatalf("lain reconnected and is still away: %+v", lain)
	}
}

// A save older than the empty-room window is rooms nobody could have been in.
func TestRoomsSavedLongAgoAreNotBroughtBack(t *testing.T) {
	f := newFixture(t, nil)
	path := filepath.Join(t.TempDir(), "rooms.json")
	if err := f.m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	room := f.create("old", ControlsEveryone, "", guest("kyle"))
	f.m.Close()
	g := newFixture(t, nil)
	g.clock.Advance(f.clock.Now().Sub(g.clock.Now()) + 7*time.Hour)
	if err := g.m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	if _, err := g.m.Get(room.ID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("a room saved seven hours ago came back: %v", err)
	}
}

// A room's clock runs to the length of the file everybody plays, not the
// provider's figure for the recording: once the file is stored, the song on and
// every row holding it take the file's length.
func TestTheRoomRunsToTheFilesOwnLength(t *testing.T) {
	f := newFixture(t, nil)
	room := f.create("lounge", ControlsEveryone, "", guest("kyle"))
	f.attach("kyle")
	on, again := f.track("on", 292_000), f.track("other", 100_000)
	f.enqueue(room.ID, "kyle", on.ID, again.ID, on.ID)
	f.advance(time.Second)
	f.m.FileLength(on.ID, 289_500)
	snap := f.get(room.ID)
	if snap.Current == nil || snap.Current.DurationMs != 289_500 {
		t.Fatalf("the song on runs to %+v, want the file's 289500ms", snap.Current)
	}
	for _, item := range snap.MasterQueue {
		if item.TrackID == on.ID && item.DurationMs != 289_500 {
			t.Fatalf("a waiting row of the same song is still %dms", item.DurationMs)
		}
		if item.TrackID == again.ID && item.DurationMs != 100_000 {
			t.Fatalf("another song's row changed to %dms", item.DurationMs)
		}
	}
	// It ends there, not three seconds later.
	f.play(289*time.Second + 500*time.Millisecond)
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != again.ID {
		t.Fatalf("at the file's end the room is on %+v, want the next song", snap.Current)
	}
}

// A room fades one song into the next: the next starts half a crossfade
// before the one playing ends (its fade-out), so every device and the bot
// overlap the two. The last song plays to its end, and a song too short to
// give up that much does too.
func TestARoomStartsTheNextSongACrossfadeEarly(t *testing.T) {
	f := newFixture(t, nil)
	f.m.crossfadeDefault, f.m.fadeOutDefault = DefaultCrossfadeMs, DefaultFadeOutMs
	room := f.create("lounge", ControlsEveryone, "", guest("kyle"))
	if room.CrossfadeMs != 5000 || room.FadeOutMs != 2500 {
		t.Fatalf("a new room fades %d in and %d out, want 5000 and 2500", room.CrossfadeMs, room.FadeOutMs)
	}
	f.attach("kyle")
	first, second, short := f.track("first", 200_000), f.track("second", 200_000), f.track("short", 19_000)
	f.enqueue(room.ID, "kyle", first.ID, second.ID, short.ID)
	f.advance(time.Second)
	f.play(196 * time.Second) // 197s in: three seconds left
	if snap := f.get(room.ID); snap.Current.Item.TrackID != first.ID {
		t.Fatal("the first song gave way with three seconds left")
	}
	f.play(1 * time.Second)
	if snap := f.get(room.ID); snap.Current.Item.TrackID != second.ID {
		t.Fatalf("2.5s from its end the room is still on %+v, want the next song fading in", snap.Current.Item)
	}
	// The next is too short to fade out of: it plays to its end.
	f.play(197500 * time.Millisecond)
	f.play(5 * time.Second)
	if snap := f.get(room.ID); snap.Current.Item.TrackID != short.ID {
		t.Fatalf("expected the short song on, got %+v", snap.Current.Item)
	}
	f.play(13 * time.Second) // 18s into a 19s song
	if snap := f.get(room.ID); snap.Current == nil || snap.Current.Item.TrackID != short.ID {
		t.Fatal("the last, short song was cut short")
	}

	// The host sets it, within reason.
	zero := int64(0)
	if _, err := f.m.UpdateSettings(room.ID, "kyle", Settings{CrossfadeMs: &zero}); err != nil {
		t.Fatal(err)
	}
	if f.get(room.ID).CrossfadeMs != 0 {
		t.Fatal("the crossfade was not turned off")
	}
	tooLong := MaxCrossfadeMs + 1
	if _, err := f.m.UpdateSettings(room.ID, "kyle", Settings{CrossfadeMs: &tooLong}); !errors.Is(err, ErrInvalidFade) {
		t.Fatalf("a crossfade past the most = %v, want refused", err)
	}
	// The fade-out is its own setting, and is how early the next song starts.
	out := int64(4000)
	if _, err := f.m.UpdateSettings(room.ID, "kyle", Settings{FadeOutMs: &out}); err != nil || f.get(room.ID).FadeOutMs != 4000 {
		t.Fatalf("setting the fade-out: %v", err)
	}
}

// A manager told to stop persisting writes nothing when it closes: a one-off
// maintenance pass must not put its stale rooms over the live server's.
func TestAManagerThatStoppedPersistingWritesNothing(t *testing.T) {
	f := newFixture(t, nil)
	path := filepath.Join(t.TempDir(), "rooms.json")
	if err := f.m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	f.create("live", ControlsEveryone, "", guest("kyle"))
	f.m.StopPersisting()
	f.m.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rooms file was written after persisting stopped: %v", err)
	}
}
