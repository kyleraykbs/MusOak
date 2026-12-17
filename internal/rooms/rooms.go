package rooms

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/config"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// Errors returned by room commands.
var (
	ErrRoomNotFound   = errors.New("room not found")
	ErrMemberNotFound = errors.New("not a member of this room")
	ErrForbidden      = errors.New("only the host may do that")
	ErrWrongPassword  = errors.New("wrong password")
	ErrNoPlayback     = errors.New("no track is playing")
	ErrInvalidVote    = errors.New("vote must be between 0.1 and 5.0")
	ErrInvalidOrder   = errors.New("queue order does not match the queue")
	ErrInvalidSeek    = errors.New("seek position must not be negative")
	ErrInvalidControl = errors.New("controls must be \"host\" or \"everyone\"")
	ErrNoSuchMember   = errors.New("nobody by that id is in this room")
	ErrKickSelf       = errors.New("the host cannot kick themselves; leave the room instead")
	ErrInvalidMode    = errors.New("mode must be \"speaker\", \"remote\" or \"hybrid\"")
	ErrInvalidPlace   = errors.New("place must be \"here\" or \"remote\"")
	ErrInvalidKeep    = errors.New("keep must be \"always\", \"leave\" or \"brief\"")
	ErrInvalidFade    = errors.New("crossfadeMs and fadeOutMs must be between 0 and 12000")
)

// A room's two fades: crossfadeMs is how long the next song fades in over,
// fadeOutMs how long the song playing fades out over - its last seconds, so
// its ending is heard - and that is how early the next song starts. The
// defaults are the last 2.5s of one song under the first 5s of the next. Zero
// is a cut, either way. The room's own settings, so everybody in it fades
// together.
const (
	DefaultCrossfadeMs int64 = 5000
	DefaultFadeOutMs   int64 = 2500
	MaxCrossfadeMs     int64 = 12000
)

// Mode is what kind of gathering a room is, which decides how the people who
// join it start out.
type Mode string

// Room modes.
const (
	// ModeSpeaker is one room, one speaker: the host's device plays, everybody
	// else's is muted, and what they queue stays through a dropped connection.
	ModeSpeaker Mode = "speaker"
	// ModeRemote is everybody somewhere else, each hearing it on their own
	// device.
	ModeRemote Mode = "remote"
	// ModeHybrid is some of each: every member says which they are.
	ModeHybrid Mode = "hybrid"
)

func validMode(mode Mode) bool {
	return mode == ModeSpeaker || mode == ModeRemote || mode == ModeHybrid
}

// Place is where a member is listening from, relative to the room's speaker.
type Place string

// Places. The empty place is a member of a hybrid room who has not said yet.
const (
	PlaceHere   Place = "here"
	PlaceRemote Place = "remote"
)

// Keep is what becomes of a member's queued songs when the member goes.
type Keep string

// Keep policies. The song that is on is the room's and plays out under all of
// them.
const (
	// KeepAlways holds the member's place: their songs stay through a dropped
	// connection and through Leave alike, until they have played or the host
	// kicks the member.
	KeepAlways Keep = "always"
	// KeepLeave keeps the songs through a dropped connection for as long as it
	// takes, and drops them when the member presses Leave.
	KeepLeave Keep = "leave"
	// KeepBrief drops the songs when the member presses Leave, and once they
	// have been gone for awayDropAfter.
	KeepBrief Keep = "brief"
)

func validKeep(keep Keep) bool {
	return keep == KeepAlways || keep == KeepLeave || keep == KeepBrief
}

// keepFor is the policy a member starts on, wherever they are: their songs
// wait through a dropped connection and go when they press Leave. (Until
// 2026-12-09 somebody elsewhere started on KeepBrief; Kyle wanted a phone that
// lost signal to keep its person's songs everywhere.) The place stays a
// parameter: it is what the default is a default for.
func keepFor(Place) Keep {
	return KeepLeave
}

// Controls decides who may drive a room.
type Controls string

// Control policies.
const (
	ControlsHost     Controls = "host"
	ControlsEveryone Controls = "everyone"
)

// Member is one participant in a room. UserID is nil for guests.
type Member struct {
	ID         string     `json:"id"`
	UserID     *uuid.UUID `json:"userId,omitempty"`
	Name       string     `json:"name"`
	JoinedAtMs int64      `json:"joinedAtMs"`
	// IconURL is the member's picture, empty for a guest. The Listening panel
	// shows it, so it travels with the member rather than needing a lookup.
	IconURL string `json:"iconUrl,omitempty"`
	// IconVersion changes when that picture does, so the panel fetches the new
	// one instead of the copy its browser has been holding.
	IconVersion int `json:"iconVersion,omitempty"`
	// Devices is how many event sockets this member has open right now: two or
	// more is the same person listening in more than one place, which is what
	// a client asks about before it leaves the room for all of them. Only a
	// snapshot carries it; the events about a member do not.
	Devices int `json:"devices,omitempty"`
	// Away marks a member whose connection went and did not come back, and who
	// had songs queued. They are kept, with their queue, so a phone that drops
	// off behind its lock screen does not take its songs out of the room; they
	// are simply not counted among the people here until they return.
	Away bool `json:"away,omitempty"`
	// Place is where the member is listening from: "here", in the room with
	// the speaker, where their own device stays muted, or "remote". Empty in a
	// hybrid room until they have said.
	Place Place `json:"place,omitempty"`
	// Keep is what becomes of their queued songs when they go.
	Keep Keep `json:"keep,omitempty"`
	// awaySinceMs is when they went away, for the policy that waits.
	awaySinceMs int64
}

// QueueItem is one entry of a member's queue: the row the queue lists and the
// song the room plays.
type QueueItem struct {
	ID         string    `json:"id"`
	TrackID    uuid.UUID `json:"trackId"`
	Title      string    `json:"title"`
	AddedBy    string    `json:"addedBy"`
	AddedAtMs  int64     `json:"addedAtMs"`
	DurationMs int64     `json:"durationMs,omitempty"`
	// ArtworkURL is a path on this server, empty when nothing is known yet. The
	// queue list shows it, and without it every row is a blank square.
	ArtworkURL string `json:"artworkUrl,omitempty"`
	// ArtistIDs lets a client open an artist's page from a queue row's menu:
	// the names alone cannot name a page.
	ArtistIDs []string `json:"artistIds,omitempty"`
	// Artists is the names in credit order, the same "artists" a track
	// response carries: the row shows them under the title, which the ids
	// alone cannot do.
	Artists []string `json:"artists,omitempty"`
	// Unverified says the song's source is a loose match nobody has confirmed;
	// its row carries a warning, and whoever queued it or leads the room is
	// asked whether it is right.
	Unverified bool `json:"unverified,omitempty"`
}

// playback is the room's current song and where the server says it is. The
// position is anchored at server time atMs so a client can extrapolate between
// the once-a-second updates.
type playback struct {
	item       QueueItem
	votes      map[string]float64
	anchor     int64
	atMs       int64
	started    bool
	paused     bool
	durationMs int64
	// unplayable names the members whose client could not fetch this song. A
	// song every member has given up on is silence the room would otherwise sit
	// through for its whole length.
	unplayable map[string]bool
}

// positionMs is where the song is at server time nowMs.
func (p *playback) positionMs(nowMs int64) int64 {
	if !p.started || p.paused {
		return p.anchor
	}
	position := p.anchor + (nowMs - p.atMs)
	if position < 0 {
		return 0
	}
	return position
}

// room is the mutable room state; every access happens under Manager.mu.
type room struct {
	id       string
	name     string
	host     string
	controls Controls
	mode     Mode
	// autoSkip lets the members' saved ratings, cast for them as a song
	// starts, skip it. The host's to set; a vote a member presses always counts.
	autoSkip bool
	// crossfadeMs is how long before a song's end the next one starts, for the
	// two to be faded into each other (see DefaultCrossfadeMs).
	crossfadeMs int64
	// fadeOutMs is how long the song playing fades out over, and how long
	// before its end the next one starts.
	fadeOutMs   int64
	password    string // join password, empty for none; never leaves the manager
	createdAtMs int64
	// owner is who the room belongs to, in a form that outlives a session: the
	// account's id when they have one, else the browser's member id. The host
	// is whoever is leading right now; the owner is who leads again when they
	// come back.
	owner     string
	ownerName string

	members map[string]*Member
	order   []string

	// queues holds each member's own queue, including the song in flight until
	// the advance drops it. master is the play order YET TO COME: the song on
	// lives in current and not in the order, so an edit made while it plays
	// can never shove a fresh song ahead of it - which is how played and
	// unplayed items used to end up in front of the song that was on.
	queues  map[string][]QueueItem
	master  []QueueItem
	current *playback

	// lastPlayedAtMs is the fairness ledger: when each member last had a turn.
	// The pending order is rebuilt from it - whoever last played longest ago
	// goes first - so a queue edit mid-song cannot hand one member two songs in
	// a row after the song on ends.
	lastPlayedAtMs map[string]int64

	// queueDirty names the member queues that changed since the last tick. The
	// tick republishes those queues, so a client that missed the immediate
	// queue_updated still gets the room's own picture of the order.
	queueDirty map[string]bool
	// idleSinceMs is when the room last made progress: a song running to a
	// listener. A room that has been going nowhere for idleRoomAfter closes.
	idleSinceMs int64
	// nobodySinceMs is when the room last had nobody connected in it; zero
	// while somebody is.
	nobodySinceMs int64
	// emptySinceMs is when the room last ran out of songs with its host not
	// connected; a room that stays that way for hostGoneAfter closes.
	emptySinceMs int64
	// closed marks a room that has been forgotten; the tick leaves it alone.
	closed bool

	// seq counts every event the room has published; a client that sees a gap
	// refetches the snapshot.
	seq int64
}

// PlaybackView is the current song's state. PositionMs is the position at AtMs
// on the server clock; a client computes where the room should be with
// position + (serverNow - atMs) while Started is true and Paused is false.
type PlaybackView struct {
	Item       QueueItem          `json:"item"`
	PositionMs int64              `json:"positionMs"`
	AtMs       int64              `json:"atMs"`
	Started    bool               `json:"started"`
	Paused     bool               `json:"paused"`
	DurationMs int64              `json:"durationMs"`
	Votes      map[string]float64 `json:"votes"`
	MeanScore  float64            `json:"meanScore"`
}

// Snapshot is a room as clients see it.
type Snapshot struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Host string `json:"host"`
	// Owner is the member the room belongs to, when they are in it: the host
	// leaving ends the room unless the host is only standing in for them.
	Owner       string                 `json:"owner,omitempty"`
	Controls    Controls               `json:"controls"`
	Mode        Mode                   `json:"mode"`
	AutoSkip    bool                   `json:"autoSkip"`
	CrossfadeMs int64                  `json:"crossfadeMs"`
	FadeOutMs   int64                  `json:"fadeOutMs"`
	CreatedAtMs int64                  `json:"createdAtMs"`
	Members     []Member               `json:"members"`
	MemberCount int                    `json:"memberCount"`
	HasPassword bool                   `json:"hasPassword"`
	Queues      map[string][]QueueItem `json:"queues"`
	MasterQueue []QueueItem            `json:"masterQueue"`
	Current     *PlaybackView          `json:"current,omitempty"`
	ServerNowMs int64                  `json:"serverNowMs"`
	Seq         int64                  `json:"seq"`
	Skip        SkipRules              `json:"skip"`
}

// SkipRules are the tunables clients show next to the vote buttons.
type SkipRules struct {
	SkipThreshold        float64 `json:"skipThreshold"`
	MinVotersForSkip     int     `json:"minVotersForSkip"`
	VoterFractionForSkip float64 `json:"voterFractionForSkip"`
}

// Store is the repository slice rooms need.
type Store interface {
	store.TrackRepo
	store.VoteRepo
	// TrackFileDurationMs is how long the file a song plays from really is,
	// which is what the room's clock runs to (see FileLength).
	TrackFileDurationMs(ctx context.Context, trackID uuid.UUID) (int64, error)
}

// leaveTimer is a pending leave and the generation it was scheduled in. A
// later socket close or a reconnect replaces the timer; the generation lets a
// timer whose Stop came too late tell that it has been superseded, so it
// cannot take a member out under the newer timer's name.
type leaveTimer struct {
	timer *time.Timer
	gen   uint64
}

// Manager owns every room.
type Manager struct {
	mu  sync.Mutex
	cfg *config.Config
	// rooms holds every open room, oldest first in roomOrder.
	rooms     map[string]*room
	roomOrder []string
	// connections counts the live event sockets per member identity. Two tabs on
	// one account are one listener: closing one window must not take them out of
	// the rooms they are still listening in.
	connections map[string]int
	// leaving holds the pending leave for a member whose last socket closed. A
	// client that reconnects drops its socket and opens another, and that gap
	// must not read as leaving the room; a tab that closed for good must.
	leaving map[string]*leaveTimer
	// leaveSeq stamps each pending leave so no two share a generation.
	leaveSeq uint64

	// outbox holds the events published while mu was held. They are sent to
	// subscribers by drain, after the lock is released: a send is a channel
	// write, and doing it under mu leaves every room handler waiting behind
	// the fan-out once a second. sendMu serialises draining so events reach
	// subscribers in the order their seq was assigned.
	outbox []Event
	sendMu sync.Mutex

	// grace is how long a member's rooms are kept after their last event
	// socket closes. It is a field so tests can shrink it; production uses
	// socketGrace.
	grace time.Duration
	// idleAfter is how long a room may go without making progress before it
	// closes itself. A field for the same reason as grace.
	idleAfter time.Duration
	// awayDropAfter is how long a member on the "brief" policy may be away
	// before their songs are dropped. A field for the same reason.
	awayDropAfter time.Duration
	// hostGoneAfter is how long a room with no songs left waits for its host
	// to reconnect before it closes. A field for the same reason.
	hostGoneAfter time.Duration
	// awayRemoveAfter is how long anybody may be away before they are taken
	// out of the room, whatever they asked for their songs. A field for the
	// same reason.
	awayRemoveAfter time.Duration
	// nobodyHereAfter is how long a room may have nobody connected in it
	// before it closes. A field for the same reason.
	nobodyHereAfter time.Duration
	// crossfadeDefault is the crossfade a new room starts with. A field so
	// tests about the room's clock can start rooms without one.
	crossfadeDefault int64
	fadeOutDefault   int64

	logger *slog.Logger
	bus    *Bus
	clock  Clock
	store  Store
	// stop closes the tick loop; nil while the loop is not running.
	stop chan struct{}

	// savePath is the file the rooms are kept in across a restart (see
	// PersistTo); empty keeps them in memory only. saveMu keeps two saves
	// from writing at once.
	savePath string
	saveMu   sync.Mutex
}

// tickEvery is how often the room clocks advance and republish. One second is
// the heartbeat clients follow: their own players run between beats, and the
// next beat is the correction.
const tickEvery = time.Second

// unknownDurationFallbackMs is how long a song whose length the server never
// learned is left playing before the tick moves on. Without a length there is
// nothing to compare the position to, so a generous window is used rather than
// stranding the room on a song that can never finish.
const unknownDurationFallbackMs = 5 * 60 * 1000

// socketGrace is how long a member's rooms are kept after their last event
// socket closes. Long enough that a client reconnecting through a dropped
// socket is not taken out of the room it is still listening to.
const socketGrace = 10 * time.Second

// idleRoomAfter is how long a room may be left to itself before it closes: no
// song running to a listener and nobody doing anything in it. Membership alone
// is not activity - a browser that joined and never opened its socket would
// otherwise keep a room alive for ever - so the clock still runs, but any
// member command puts it back (see touchedLocked), and a room people are using
// is not one to close under them.
const idleRoomAfter = 2 * time.Hour

// awayDropAfter is how long a member who asked for it is waited for before
// their queued songs are dropped: long enough for a tab that reloaded or a
// phone that changed networks, short enough that a remote room is not left
// playing the songs of somebody who went to bed.
const awayDropAfter = 3 * time.Minute

// hostGoneAfter is how long a room that has run out of songs waits for its
// host to come back before it ends: long enough for a tunnel or a phone that
// slept, short enough that an abandoned room does not linger.
const hostGoneAfter = 5 * time.Minute

// awayRemoveAfter is how long a member may be away before they are taken out
// of the room, songs and all, whatever their keep policy: half a day is past
// any tunnel or lock screen, and a member held for ever keeps a room nobody
// is in from ever ending.
const awayRemoveAfter = 12 * time.Hour

// nobodyHereAfter is how long a room may go with nobody connected in it before
// it closes, songs or no songs. A room's clock only runs while somebody is
// listening, so a room everybody walked away from with songs still queued
// would otherwise sit there for ever.
const nobodyHereAfter = 6 * time.Hour

// NewManager returns a room manager. The store is what queue rows read their
// titles and artwork from, and what votes are kept in.
func NewManager(cfg *config.Config, st Store, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		rooms:         make(map[string]*room),
		connections:   make(map[string]int),
		leaving:       make(map[string]*leaveTimer),
		cfg:           cfg,
		logger:        logger,
		bus:           NewBus(),
		clock:         realClock{},
		store:         st,
		grace:         socketGrace,
		idleAfter:     idleRoomAfter,
		awayDropAfter: awayDropAfter,
		hostGoneAfter: hostGoneAfter,

		awayRemoveAfter: awayRemoveAfter,
		nobodyHereAfter: nobodyHereAfter,

		crossfadeDefault: DefaultCrossfadeMs,
		fadeOutDefault:   DefaultFadeOutMs,
	}
}

// Connect records that a member has an event socket open, and cancels a leave
// that was waiting on the old one. roomID is the room the socket follows, or
// empty for one that follows them all: an away member is back in the room
// their socket is for, not in one they left their songs in and walked out of.
func (m *Manager) Connect(memberID, roomID string) {
	if memberID == "" {
		return
	}
	m.mu.Lock()
	defer m.unlock()
	if entry, ok := m.leaving[memberID]; ok {
		entry.timer.Stop()
		delete(m.leaving, memberID)
	}
	m.connections[memberID]++
	for _, id := range m.roomOrder {
		if room, ok := m.rooms[id]; ok && (roomID == "" || roomID == id) {
			m.backLocked(room, memberID)
		}
	}
}

// backLocked marks an away member as here again: their socket is open. The
// room is theirs to lead again if it was theirs to begin with.
func (m *Manager) backLocked(room *room, memberID string) {
	member, ok := room.members[memberID]
	if !ok || !member.Away {
		return
	}
	member.Away = false
	member.awaySinceMs = 0
	m.logger.Info("room member back", "room", room.id, "member", memberID)
	m.publishLocked(room, EventMemberUpdated, map[string]any{"member": *member, "memberCount": len(room.members)})
	if !m.takeHostLocked(room, *member) {
		m.promoteHostLocked(room)
	}
	m.touchedLocked(room)
}

// lapsedLocked is what a room does about a member whose connection has stayed
// closed. One with nothing queued has left. One with songs queued is kept as
// away, songs and all: phones drop their connection behind a lock screen while
// their owner is still listening, and a queue that vanishes each time that
// happens is a queue nobody can rely on. An away member leaves when their songs
// have played out, when they asked to be waited for only briefly and that time
// is up (both in tickRoomLocked), when the host kicks them (see Kick), or when
// the room is closed for having nobody here.
func (m *Manager) lapsedLocked(room *room, memberID string) {
	member, ok := room.members[memberID]
	if !ok {
		return
	}
	// Losing every connection is not leaving: a car in a tunnel, a phone behind
	// its lock screen. The member stays, shown as away, songs and all - what
	// becomes of the songs is their keep policy's - and is back the moment a
	// connection of theirs is.
	if member.Away {
		return
	}
	member.Away = true
	member.awaySinceMs = m.nowMsLocked()
	m.logger.Info("room member away", "room", room.id, "member", memberID,
		"queued", len(room.queues[memberID]), "keep", member.Keep)
	m.publishLocked(room, EventMemberUpdated, map[string]any{"member": *member, "memberCount": len(room.members)})
	// A room led by somebody who is not here is a room nobody can drive.
	m.promoteHostLocked(room)
}

// Disconnect drops one of a member's event sockets, and takes them out of every
// room they were in once it was the last one and the grace has passed.
//
// A tab that closes is a listener that has gone: without this, a member who shut
// the window sits in the room for ever. A second tab on the same account keeps
// them there, and so does a client that is only reconnecting - only the last
// socket, staying closed, is a leave.
func (m *Manager) Disconnect(memberID string) {
	if memberID == "" {
		return
	}
	m.mu.Lock()
	defer m.unlock()
	if m.connections[memberID] > 1 {
		m.connections[memberID]--
		return
	}
	delete(m.connections, memberID)
	if entry, ok := m.leaving[memberID]; ok {
		entry.timer.Stop()
	}
	m.leaveSeq++
	gen := m.leaveSeq
	m.leaving[memberID] = &leaveTimer{
		timer: time.AfterFunc(m.grace, func() { m.leaveAfterGrace(memberID, gen) }),
		gen:   gen,
	}
}

// leaveAfterGrace takes a member out of every room they are in, once the grace
// has passed with no socket of theirs coming back. It only does so for the
// leave it was scheduled for: a reconnect or a later close replaces the timer,
// and a Stop that came too late must not run a leave for a member who is back.
func (m *Manager) leaveAfterGrace(memberID string, gen uint64) {
	m.mu.Lock()
	defer m.unlock()
	entry, ok := m.leaving[memberID]
	if !ok || entry.gen != gen {
		return
	}
	delete(m.leaving, memberID)
	if m.connections[memberID] > 0 {
		return
	}
	for _, id := range append([]string(nil), m.roomOrder...) {
		room, ok := m.rooms[id]
		if !ok {
			continue
		}
		m.lapsedLocked(room, memberID)
	}
}

// Bus exposes the event stream.
func (m *Manager) Bus() *Bus { return m.bus }

// Subscribe returns a channel of every room's events and a cancel function.
func (m *Manager) Subscribe() (<-chan Event, func()) { return m.bus.Subscribe() }

// SubscribeRoom returns a channel of one room's events and a cancel function.
// A connection subscribes to its own room, so another room's heartbeat cannot
// fill its buffer and force its own events to be dropped.
func (m *Manager) SubscribeRoom(roomID string) (<-chan Event, func()) {
	return m.bus.SubscribeRoom(roomID)
}

// Start begins the room clock: one tick a second advances and republishes every
// room. It is called once by the server; a manager that was never started is
// driven by tests through tick directly. Starting twice is a no-op.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.stop != nil {
		m.unlock()
		return
	}
	stop := make(chan struct{})
	m.stop = stop
	m.unlock()
	go m.run(stop)
}

// run is the tick loop.
func (m *Manager) run(stop <-chan struct{}) {
	ticker := time.NewTicker(tickEvery)
	defer ticker.Stop()
	saving := time.NewTicker(saveEvery)
	defer saving.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			m.tick(m.NowMs())
		case <-saving.C:
			m.save()
		}
	}
}

// tick advances every room's clock by one beat. It is unexported and takes
// the time so tests can drive it with a held clock instead of waiting.
func (m *Manager) tick(nowMs int64) {
	m.mu.Lock()
	defer m.unlock()
	for _, id := range append([]string(nil), m.roomOrder...) {
		room, ok := m.rooms[id]
		if !ok || room.closed {
			continue
		}
		m.tickRoomLocked(room, nowMs)
	}
}

// tickRoomLocked is one room's beat: start it if it has a queue and a listener,
// move past every song that has ended, republish the anchored position, and
// close a room left to itself. A room people are using is kept open by
// touchedLocked, which the member commands call; the beat only counts the
// silence in between.
func (m *Manager) tickRoomLocked(room *room, nowMs int64) {
	listening := m.anyoneListeningLocked(room)
	// A room whose members are all away is playing to nobody anyone can vouch
	// for. Its clock still runs - a phone behind its lock screen is following
	// it - but it is not progress, so the idle window is what ends it.
	here := m.presentLocked(room) > 0
	playing := room.current != nil && room.current.started && !room.current.paused
	// A song running to a listener is progress; its clock is put back so the
	// idle window only counts the time a room is doing nothing.
	if playing && listening && here {
		room.idleSinceMs = nowMs
	}

	if listening {
		published := false
		if room.current == nil && len(room.master) > 0 {
			published = m.beginLocked(room)
		}
		for m.finishedLocked(room, nowMs) {
			if m.advanceLocked(room, "ended", "") {
				published = true
			}
		}
		// A member leaving can be what makes a song nobody's: the ones still
		// here had all said they cannot play it.
		if m.nobodyCanPlayLocked(room) && m.advanceLocked(room, "unplayable", "") {
			published = true
		}
		// A beat carries the queue the server's own advance changed; a member's
		// edit announced itself the moment it was made.
		for memberID := range room.queueDirty {
			m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, memberID))
		}
		room.queueDirty = nil
		// The heartbeat: the anchored state again this second, unless the beat
		// already published it while starting or advancing.
		if room.current != nil && !published {
			m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
		}
	}
	if room.closed {
		return
	}

	// Somebody away who asked to be waited for only briefly has been: their
	// waiting songs go (the one on plays out), and they stay, greyed, until they
	// are back or the room ends.
	for _, memberID := range room.order {
		member, ok := room.members[memberID]
		if !ok || !member.Away || member.Keep != KeepBrief || member.awaySinceMs == 0 {
			continue
		}
		if nowMs-member.awaySinceMs >= m.awayDropAfter.Milliseconds() {
			m.dropWaitingLocked(room, memberID)
		}
	}

	// Somebody away for half a day has gone, whatever they asked to be done
	// with their songs.
	for _, memberID := range append([]string(nil), room.order...) {
		member, ok := room.members[memberID]
		if !ok || !member.Away || member.awaySinceMs == 0 {
			continue
		}
		if nowMs-member.awaySinceMs < m.awayRemoveAfter.Milliseconds() {
			continue
		}
		m.logger.Info("room: a member away too long taken out", "room", room.id, "member", memberID,
			"away_for", m.awayRemoveAfter.String())
		if m.removeLocked(room, memberID, map[string]any{"away": true}) == nil {
			return // they were the last one, and the room has closed
		}
	}

	// A room with nobody connected in it for long enough is over, songs or no
	// songs: its clock stopped with the last listener, so it would never run
	// out of them by itself.
	if !m.anyoneConnectedLocked(room) {
		if room.nobodySinceMs == 0 {
			room.nobodySinceMs = nowMs
		}
		if nowMs-room.nobodySinceMs >= m.nobodyHereAfter.Milliseconds() {
			m.logger.Info("room: nobody here for too long; closing", "room", room.id,
				"name", room.name, "empty_for", m.nobodyHereAfter.String())
			m.closeRoomLocked(room, "Nobody was in the room for "+hoursText(m.nobodyHereAfter)+".")
			return
		}
	} else {
		room.nobodySinceMs = 0
	}

	// A room ends when it has run out of songs and its host is not connected -
	// for long enough that a tunnel is not an ending - or when the host leaves
	// (see Leave). Songs still to play keep it going whoever is connected: the
	// server's clock is the room, and the people in it catch up when they can.
	hasSongs := room.current != nil || len(room.master) > 0
	if !hasSongs && !m.hostConnectedLocked(room) {
		if room.emptySinceMs == 0 {
			room.emptySinceMs = nowMs
		}
		if nowMs-room.emptySinceMs >= m.hostGoneAfter.Milliseconds() {
			m.logger.Info("room: out of songs with its host gone; closing", "room", room.id, "name", room.name)
			m.closeRoomLocked(room, "The room ran out of songs while its host was away.")
			return
		}
	} else {
		room.emptySinceMs = 0
	}

	// A room paused with nobody connected is a room everybody walked away
	// from: it closes after the idle window rather than waiting for ever.
	paused := room.current != nil && room.current.paused
	if paused && !here {
		if room.idleSinceMs == 0 {
			room.idleSinceMs = nowMs
		}
		if nowMs-room.idleSinceMs >= m.idleAfter.Milliseconds() {
			m.logger.Info("room: closing a room paused with nobody here", "room", room.id,
				"name", room.name, "idle_for", m.idleAfter.String())
			m.closeRoomLocked(room, "")
		}
		return
	}
	room.idleSinceMs = nowMs
}

// anyoneConnectedLocked reports whether any member who is not away has a
// connection open.
func (m *Manager) anyoneConnectedLocked(room *room) bool {
	for id, member := range room.members {
		if !member.Away && m.connections[id] > 0 {
			return true
		}
	}
	return false
}

// hoursText says a duration in whole hours, or minutes under one.
func hoursText(d time.Duration) string {
	if d < time.Hour {
		minutes := int(d / time.Minute)
		if minutes == 1 {
			return "a minute"
		}
		return fmt.Sprintf("%d minutes", minutes)
	}
	hours := int(d / time.Hour)
	if hours == 1 {
		return "an hour"
	}
	return fmt.Sprintf("%d hours", hours)
}

// hostConnectedLocked reports whether the room's host has a connection open.
func (m *Manager) hostConnectedLocked(room *room) bool {
	host, ok := room.members[room.host]
	return ok && !host.Away && m.connections[room.host] > 0
}

// dropWaitingLocked takes a member's waiting songs out of the room, leaving
// the one that is on to play out.
func (m *Manager) dropWaitingLocked(room *room, memberID string) {
	items := room.queues[memberID]
	if len(items) == 0 {
		return
	}
	kept := items[:0:0]
	for _, item := range items {
		if room.current != nil && item.ID == room.current.item.ID {
			kept = append(kept, item)
		}
	}
	if len(kept) == len(items) {
		return
	}
	room.queues[memberID] = kept
	recomputeMasterLocked(room)
	m.logger.Info("room: an away member's waiting songs dropped", "room", room.id, "member", memberID,
		"dropped", len(items)-len(kept))
	m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, memberID))
}

// overlapLocked is how long before the song on ends the next one starts:
// half the room's crossfade (the song on's fade-out), when there is a next
// song to fade into and the song on is long enough to give up that much of
// its end (a fade over most of a short song is not a fade, it is two songs at
// once).
func (m *Manager) overlapLocked(room *room) int64 {
	if room.fadeOutMs <= 0 || len(room.master) == 0 || room.current == nil {
		return 0
	}
	if room.current.durationMs < 4*room.fadeOutMs {
		return 0
	}
	return room.fadeOutMs
}

// touchedLocked puts a room's idle clock back because a member did something in
// it. Membership is the durable "somebody is here" fact, but a member who
// joined and never opened a socket is not activity a room should live on for
// ever, so it is commands - not mere presence - that keep the idle window open.
func (m *Manager) touchedLocked(room *room) {
	room.idleSinceMs = m.nowMsLocked()
}

// finishedLocked reports whether the current song has played out at nowMs:
// its end, or the crossfade before its end when there is a song to fade into.
func (m *Manager) finishedLocked(room *room, nowMs int64) bool {
	current := room.current
	if current == nil || !current.started || current.paused {
		return false
	}
	if current.durationMs > 0 {
		return current.positionMs(nowMs) >= current.durationMs-m.overlapLocked(room)
	}
	// The length was never learned, so there is nothing to measure against: a
	// long fallback window of play moves the room on rather than stranding it.
	return nowMs-current.atMs >= unknownDurationFallbackMs
}

// Close stops the room clock and the pending leave timers, and saves the
// rooms when PersistTo named a file for them.
func (m *Manager) Close() {
	m.mu.Lock()
	stop := m.stop
	m.stop = nil
	m.unlock()
	if stop != nil {
		close(stop)
	}

	m.mu.Lock()
	for memberID, entry := range m.leaving {
		entry.timer.Stop()
		delete(m.leaving, memberID)
	}
	m.unlock()
	m.save()
}

// SetClock replaces the clock; it exists for tests that hold time still.
func (m *Manager) SetClock(c Clock) {
	m.mu.Lock()
	defer m.unlock()
	m.clock = c
}

// NowMs is the server clock rooms stamp state with.
func (m *Manager) NowMs() int64 {
	m.mu.Lock()
	defer m.unlock()
	return m.nowMsLocked()
}

func (m *Manager) nowMsLocked() int64 { return m.clock.Now().UnixMilli() }

// Create opens a room with host as its first member. The password is kept in
// memory only; empty means anyone may join.
func (m *Manager) Create(name string, controls Controls, password string, host Member) (*Snapshot, error) {
	return m.CreateRoom(CreateOptions{Name: name, Controls: controls, Password: password}, host)
}

// CreateOptions are what a room is made with. Empty fields take the defaults:
// everyone drives, no password, hybrid.
type CreateOptions struct {
	Name     string
	Controls Controls
	Password string
	Mode     Mode
}

// CreateRoom is Create with every option.
func (m *Manager) CreateRoom(options CreateOptions, host Member) (*Snapshot, error) {
	name, controls, password, mode := options.Name, options.Controls, options.Password, options.Mode
	if controls == "" {
		controls = ControlsEveryone
	}
	if controls != ControlsHost && controls != ControlsEveryone {
		return nil, ErrInvalidControl
	}
	if mode == "" {
		mode = ModeHybrid
	}
	if !validMode(mode) {
		return nil, ErrInvalidMode
	}
	if host.Place != "" && host.Place != PlaceHere && host.Place != PlaceRemote {
		return nil, ErrInvalidPlace
	}
	if host.Keep != "" && !validKeep(host.Keep) {
		return nil, ErrInvalidKeep
	}

	m.mu.Lock()
	defer m.unlock()

	id := uuid.NewString()
	if name == "" {
		name = "room " + id[:8]
	}
	host.JoinedAtMs = m.nowMsLocked()
	host.Away, host.awaySinceMs = false, 0
	settleMember(mode, &host, true)
	room := &room{
		id:             id,
		mode:           mode,
		name:           name,
		host:           host.ID,
		owner:          ownerIdentity(host),
		ownerName:      host.Name,
		controls:       controls,
		crossfadeMs:    m.crossfadeDefault,
		fadeOutMs:      m.fadeOutDefault,
		password:       password,
		createdAtMs:    m.nowMsLocked(),
		members:        map[string]*Member{host.ID: &host},
		order:          []string{host.ID},
		queues:         map[string][]QueueItem{host.ID: {}},
		lastPlayedAtMs: map[string]int64{},
		queueDirty:     map[string]bool{},
		idleSinceMs:    m.nowMsLocked(),
	}
	m.rooms[id] = room
	m.roomOrder = append(m.roomOrder, id)

	m.publishLocked(room, EventMemberJoined, map[string]any{"member": host, "memberCount": 1})
	m.logger.Info("room created", "room", id, "host", host.ID, "controls", controls, "mode", mode)
	return m.snapshotLocked(room), nil
}

// settleMember fills in where a member is and what becomes of their songs,
// for whatever they did not say themselves. The room's mode decides: in a
// speaker room everybody is with the speaker, in a remote one nobody is, and a
// hybrid room asks - so a member there has no place until they answer, and is
// treated as remote meanwhile. The host of a room with a speaker is the one
// who has it.
func settleMember(mode Mode, member *Member, host bool) {
	if member.Place == "" {
		switch {
		case mode == ModeRemote:
			member.Place = PlaceRemote
		case mode == ModeSpeaker || host:
			member.Place = PlaceHere
		}
	}
	if member.Keep == "" {
		member.Keep = keepFor(member.Place)
	}
}

// List returns every room, oldest first.
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	defer m.unlock()

	out := make([]Snapshot, 0, len(m.roomOrder))
	for _, id := range m.roomOrder {
		if room, ok := m.rooms[id]; ok {
			out = append(out, *m.snapshotLocked(room))
		}
	}
	return out
}

// OpenTo reports whether memberID may see everything in a room: anybody, for a
// room without a password; its members only, for a room with one. A room that
// is no longer there has nothing left to hide, so the event that says it closed
// still reaches the sockets that were following it.
func (m *Manager) OpenTo(roomID, memberID string) bool {
	m.mu.Lock()
	defer m.unlock()
	room, ok := m.rooms[roomID]
	if !ok {
		return true
	}
	if room.password == "" {
		return true
	}
	_, member := room.members[memberID]
	return memberID != "" && member
}

// Redacted is what somebody outside a password room may know of it: that it
// is there, what it is called and how many are in it - enough to find it and
// knock - and none of who they are or what they are playing.
func (s Snapshot) Redacted() Snapshot {
	return Snapshot{
		ID: s.ID, Name: s.Name, Controls: s.Controls, Mode: s.Mode, CreatedAtMs: s.CreatedAtMs,
		MemberCount: s.MemberCount, HasPassword: s.HasPassword,
		ServerNowMs: s.ServerNowMs, Seq: s.Seq, Skip: s.Skip,
		Members: []Member{}, Queues: map[string][]QueueItem{}, MasterQueue: []QueueItem{},
	}
}

// Get returns one room's state.
func (m *Manager) Get(roomID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, ok := m.rooms[roomID]
	if !ok {
		return nil, ErrRoomNotFound
	}
	return m.snapshotLocked(room), nil
}

// ownerIdentity is what a member is known by across sessions: their account
// when they have one, else the browser's own member id. Two tabs of one account
// are one owner, and a guest keeps the id their browser remembered, so the host
// who steps out and comes back is still the host rather than a stranger in
// their own room.
func ownerIdentity(member Member) string {
	if member.UserID != nil {
		return "user:" + member.UserID.String()
	}
	return "member:" + member.ID
}

// promoteHostLocked gives the room a new leader: the owner when they are still
// here, and otherwise whoever has been in the room longest.
//
// Somebody who is away cannot lead, so the people here are asked first. With
// nobody here the host is left alone while they are still a member - there is
// no one to hand the room to - and passed to an away member only when the host
// has gone altogether, so the room always names a member as its host.
func (m *Manager) promoteHostLocked(room *room) {
	if host, ok := room.members[room.host]; ok && !host.Away {
		return
	}
	next := hostCandidateLocked(room, false)
	if next == "" {
		if _, still := room.members[room.host]; still {
			return
		}
		next = hostCandidateLocked(room, true)
	}
	if next == "" || next == room.host {
		return
	}
	previous := room.host
	room.host = next
	m.logger.Info("room host promoted", "room", room.id, "host", next, "was", previous)
	m.publishLocked(room, EventHostChanged, map[string]any{"host": next, "was": previous})
}

// hostCandidateLocked is who would lead the room next: the owner when they are
// in it, and otherwise whoever has been in it longest. Away members are only
// considered when asked for.
func hostCandidateLocked(room *room, away bool) string {
	next := ""
	for _, memberID := range room.order {
		member, ok := room.members[memberID]
		if !ok || (member.Away && !away) {
			continue
		}
		if next == "" {
			next = memberID
		}
		if room.owner != "" && ownerIdentity(*member) == room.owner {
			return memberID
		}
	}
	return next
}

// presentLocked counts the members who are here rather than away.
func (m *Manager) presentLocked(room *room) int {
	count := 0
	for _, member := range room.members {
		if !member.Away {
			count++
		}
	}
	return count
}

// takeHostLocked makes a returning owner the host again. The room is theirs;
// whoever has been leading it steps aside without leaving it.
func (m *Manager) takeHostLocked(room *room, member Member) bool {
	if room.owner == "" || ownerIdentity(member) != room.owner || room.host == member.ID {
		return false
	}
	previous := room.host
	room.host = member.ID
	m.logger.Info("room host returned", "room", room.id, "host", member.ID, "was", previous)
	m.publishLocked(room, EventHostChanged, map[string]any{"host": member.ID, "was": previous})
	return true
}

// withoutMember is the order with one member's id taken out, keeping the rest
// as it was.
func withoutMember(order []string, memberID string) []string {
	out := make([]string, 0, len(order))
	for _, id := range order {
		if id != memberID {
			out = append(out, id)
		}
	}
	return out
}

// Join adds a member (or refreshes an existing one) and returns the room. A
// member arriving while a song is playing follows it like everybody else; there
// is nothing to prepare and nothing to wait for. The password must match when
// the room has one.
//
// `supersedes` names a member this one replaces: a browser that joined as a
// guest and has since signed in, whose account is a different member id. What
// that member had queued comes across - it was the same person - and the
// membership it goes, so the room does not show somebody twice.
func (m *Manager) Join(roomID string, member Member, password, supersedes string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if room.password != "" && subtle.ConstantTimeCompare([]byte(room.password), []byte(password)) != 1 {
		return nil, ErrWrongPassword
	}
	if member.Place != "" && member.Place != PlaceHere && member.Place != PlaceRemote {
		return nil, ErrInvalidPlace
	}
	if member.Keep != "" && !validKeep(member.Keep) {
		return nil, ErrInvalidKeep
	}
	member.Away, member.awaySinceMs = false, 0
	before, known := room.members[member.ID]
	if known {
		// Somebody already in the room is who they were: what they said about
		// where they are and what to do with their songs stands unless this
		// join says otherwise.
		if member.Place == "" {
			member.Place = before.Place
		}
		if member.Keep == "" {
			member.Keep = before.Keep
		}
	}
	if !known {
		room.order = append(room.order, member.ID)
		room.queues[member.ID] = []QueueItem{}
	}
	if supersedes != "" && supersedes != member.ID {
		// Only a guest is replaced: a browser that signed in takes over the
		// guest it was. An account is never somebody else's earlier self.
		if previous, wasThere := room.members[supersedes]; wasThere && previous.UserID == nil {
			if len(room.queues[member.ID]) == 0 {
				// Every item says whose queue it is in, and that is how a
				// played song is found again to be dropped: an item carried
				// across under the old id is never found, stays in the queue,
				// and plays again the next time the order is rebuilt.
				adopted := append([]QueueItem(nil), room.queues[supersedes]...)
				for i := range adopted {
					adopted[i].AddedBy = member.ID
				}
				room.queues[member.ID] = adopted
				if room.current != nil && room.current.item.AddedBy == supersedes {
					room.current.item.AddedBy = member.ID
				}
			}
			// The same person's turn and vote, under the id they have now.
			if at, had := room.lastPlayedAtMs[supersedes]; had {
				if at > room.lastPlayedAtMs[member.ID] {
					room.lastPlayedAtMs[member.ID] = at
				}
				delete(room.lastPlayedAtMs, supersedes)
			}
			if room.current != nil {
				if score, voted := room.current.votes[supersedes]; voted {
					if _, already := room.current.votes[member.ID]; !already {
						room.current.votes[member.ID] = score
					}
					delete(room.current.votes, supersedes)
				}
			}
			// The member being replaced is the same person: if they were leading
			// the room, the id taking their place leads it now.
			wasHost := room.host == supersedes
			delete(room.members, supersedes)
			delete(room.queues, supersedes)
			room.order = withoutMember(room.order, supersedes)
			if wasHost {
				room.host = member.ID
			}
			m.publishLocked(room, EventMemberLeft, map[string]any{
				"memberId": supersedes, "memberCount": len(room.members),
			})
		}
	}
	member.JoinedAtMs = m.nowMsLocked()
	settleMember(room.mode, &member, room.host == member.ID)
	room.members[member.ID] = &member
	// The room belongs to its owner, so a host who stepped out and came back
	// leads it again rather than sitting in their own room as a guest.
	// And a room whose host is away is led by whoever is here.
	if !m.takeHostLocked(room, member) {
		m.promoteHostLocked(room)
	}
	m.touchedLocked(room)
	recomputeMasterLocked(room)

	m.publishLocked(room, EventMemberJoined, map[string]any{"member": member, "memberCount": len(room.members)})
	if !known || supersedes != "" {
		m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, member.ID))
	}
	m.startIfListeningLocked(room)
	return m.snapshotLocked(room), nil
}

// Leave removes a member. A room without members is closed; a room without its
// host promotes the longest-standing member.
//
// A member who asked for their place to be held (KeepAlways) and has songs
// queued does not take them along: they become away, as if their connection
// had dropped, and every device of theirs is told they left. They are out of
// the room in every way that matters to them, and their songs keep their turns.
func (m *Manager) Leave(roomID, memberID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	member, ok := room.members[memberID]
	if !ok {
		return nil, ErrMemberNotFound
	}
	// The host leaving ends the room for everybody - unless they are only
	// standing in while its owner is away, in which case they leave like
	// anybody else and the room waits for its owner.
	if memberID == room.host && !m.ownerAwayLocked(room, memberID) {
		m.logger.Info("room: the host left; closing", "room", room.id, "host", memberID)
		m.closeRoomLocked(room, "The host ended the room.")
		return nil, nil
	}
	if member.Keep == KeepAlways && len(room.queues[memberID]) > 0 && m.presentLocked(room) > 1 {
		member.Away = true
		member.awaySinceMs = m.nowMsLocked()
		if room.current != nil {
			delete(room.current.votes, memberID)
		}
		m.logger.Info("room member left, place held", "room", room.id, "member", memberID,
			"queued", len(room.queues[memberID]))
		m.publishLocked(room, EventMemberUpdated, map[string]any{
			"member": *member, "memberCount": len(room.members), "left": true,
		})
		m.promoteHostLocked(room)
		return m.snapshotLocked(room), nil
	}
	return m.leaveLocked(room, memberID), nil
}

// End ends the room for everybody in it. It is the host's to do, and the
// owner's: somebody standing in while the owner is away leads the room but it
// is not theirs to end, unless it has no owner at all.
func (m *Manager) End(roomID, memberID string) error {
	m.mu.Lock()
	defer m.unlock()
	room, err := m.roomLocked(roomID)
	if err != nil {
		return err
	}
	member, ok := room.members[memberID]
	if !ok {
		return ErrMemberNotFound
	}
	owner := room.owner != "" && ownerIdentity(*member) == room.owner
	if !owner && (memberID != room.host || m.ownerAwayLocked(room, memberID)) {
		return ErrForbidden
	}
	m.logger.Info("room: ended by its host", "room", room.id, "by", memberID)
	m.closeRoomLocked(room, "The host ended the room.")
	return nil
}

// ownerAwayLocked reports whether the room's owner is a member other than
// memberID: the host is then a stand-in.
func (m *Manager) ownerAwayLocked(room *room, memberID string) bool {
	if room.owner == "" {
		return false
	}
	for id, member := range room.members {
		if id != memberID && ownerIdentity(*member) == room.owner {
			return true
		}
	}
	return false
}

// leaveLocked is Leave's body, for callers that already hold the lock.
func (m *Manager) leaveLocked(room *room, memberID string) *Snapshot {
	return m.removeLocked(room, memberID, nil)
}

// removeLocked takes a member out of the room. `why` is added to the
// member_left event, for a leave that was not the member's own doing.
func (m *Manager) removeLocked(room *room, memberID string, why map[string]any) *Snapshot {
	delete(room.members, memberID)
	room.order = removeString(room.order, memberID)
	// A member who leaves takes their queue with them. The song that is on is
	// not part of that: it is the room's now, and plays to its end.
	delete(room.queues, memberID)
	recomputeMasterLocked(room)
	if room.current != nil {
		delete(room.current.votes, memberID)
	}
	left := map[string]any{"memberId": memberID, "memberCount": len(room.members)}
	for key, value := range why {
		left[key] = value
	}
	m.publishLocked(room, EventMemberLeft, left)
	m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, memberID))

	if len(room.members) == 0 {
		// The last member leaving closes the room; that is still a successful
		// leave, so callers are not told the room was missing.
		m.closeRoomLocked(room, "")
		return nil
	}
	if room.host == memberID {
		m.promoteHostLocked(room)
	}
	return m.snapshotLocked(room)
}

// Kick takes a member out of the room, and their queue with them. It is the
// host's to do, to anybody but themselves: somebody away whose songs are still
// taking turns, or somebody here who should not be. The song that is on plays
// out. Nothing stops a kicked member joining again; a room that wants to keep
// people out has a password.
func (m *Manager) Kick(roomID, memberID, targetID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if _, ok := room.members[memberID]; !ok {
		return nil, ErrMemberNotFound
	}
	if memberID != room.host {
		return nil, ErrForbidden
	}
	if targetID == memberID {
		return nil, ErrKickSelf
	}
	if _, ok := room.members[targetID]; !ok {
		return nil, ErrNoSuchMember
	}
	m.logger.Info("room member kicked", "room", room.id, "member", targetID, "by", memberID)
	m.touchedLocked(room)
	return m.removeLocked(room, targetID, map[string]any{"kicked": true, "by": memberID}), nil
}

// MemberSettings are what a member may change about themselves in a room. A
// nil field is left as it is.
type MemberSettings struct {
	Place *Place `json:"place,omitempty"`
	Keep  *Keep  `json:"keep,omitempty"`
}

// UpdateMember changes where a member says they are and what becomes of their
// queued songs when they go. Saying where they are without saying what to do
// with the songs takes that place's usual answer.
func (m *Manager) UpdateMember(roomID, memberID string, settings MemberSettings) (*Snapshot, error) {
	if settings.Place != nil && *settings.Place != PlaceHere && *settings.Place != PlaceRemote {
		return nil, ErrInvalidPlace
	}
	if settings.Keep != nil && !validKeep(*settings.Keep) {
		return nil, ErrInvalidKeep
	}
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	member, ok := room.members[memberID]
	if !ok {
		return nil, ErrMemberNotFound
	}
	before := *member
	if settings.Place != nil {
		member.Place = *settings.Place
		if settings.Keep == nil {
			member.Keep = keepFor(member.Place)
		}
	}
	if settings.Keep != nil {
		member.Keep = *settings.Keep
	}
	if before.Place != member.Place || before.Keep != member.Keep {
		m.publishLocked(room, EventMemberUpdated, map[string]any{"member": *member, "memberCount": len(room.members)})
	}
	return m.snapshotLocked(room), nil
}

// queueSource is everything a queue row shows about one track, read before the
// manager's lock is taken: the store is its own lock, and holding the manager's
// while querying it lets one slow read stall every room.
type queueSource struct {
	track       *store.Track
	artwork     string
	artistIDs   []string
	artistNames []string
	// durationMs is how long the song is heard for: its stored file's length
	// when there is one, the recording's otherwise.
	durationMs int64
}

// loadQueueTracks reads what each of trackIDs contributes to a queue row. It
// touches no room state and takes no lock.
func (m *Manager) loadQueueTracks(ctx context.Context, trackIDs []uuid.UUID) ([]queueSource, error) {
	sources := make([]queueSource, 0, len(trackIDs))
	for _, trackID := range trackIDs {
		track, err := m.store.Track(ctx, trackID)
		if err != nil {
			return nil, err
		}
		src := queueSource{track: track, artwork: track.ArtworkURL, durationMs: track.DurationMs}
		// The file, when it is here already, is what will be heard.
		if ms, err := m.store.TrackFileDurationMs(ctx, track.ID); err == nil && ms > 0 {
			src.durationMs = ms
		}
		if src.artwork == "" {
			if url, err := m.store.TrackArtwork(ctx, track.ID); err == nil {
				src.artwork = url
			}
		}
		if artists, err := m.store.TrackArtists(ctx, track.ID); err == nil {
			src.artistIDs = make([]string, 0, len(artists))
			src.artistNames = make([]string, 0, len(artists))
			for _, artist := range artists {
				src.artistIDs = append(src.artistIDs, artist.ID.String())
				src.artistNames = append(src.artistNames, artist.Name)
			}
		}
		sources = append(sources, src)
	}
	return sources, nil
}

// queueItemLocked builds the row a track takes in a member's queue from a
// source loadQueueTracks already read: the title, length and artwork the list
// shows, and the artist ids its menu opens.
func (m *Manager) queueItemLocked(memberID string, src queueSource) QueueItem {
	return QueueItem{
		ID:         uuid.NewString(),
		TrackID:    src.track.ID,
		Title:      src.track.Title,
		AddedBy:    memberID,
		AddedAtMs:  m.nowMsLocked(),
		DurationMs: src.durationMs,
		ArtworkURL: src.artwork,
		ArtistIDs:  src.artistIDs,
		Artists:    src.artistNames,
		Unverified: src.track.Unverified(),
	}
}

// FileLength is the media store telling the rooms how long a song's file is,
// once it has been stored or cut. A room's clock runs to the length it was
// told, and the provider's figure for a recording is often a few seconds off
// the file everybody plays: shorter, and a listener whose file ran out moved
// on by itself, then was dragged back to the start when the room caught up;
// longer, and the room cut the song. Every row holding the song takes the
// file's length, and the song on takes it too and says so.
func (m *Manager) FileLength(trackID uuid.UUID, durationMs int64) {
	if durationMs <= 0 {
		return
	}
	m.mu.Lock()
	defer m.unlock()
	for _, id := range m.roomOrder {
		room, ok := m.rooms[id]
		if !ok || room.closed {
			continue
		}
		for memberID, items := range room.queues {
			changed := false
			for i := range items {
				if items[i].TrackID == trackID && items[i].DurationMs != durationMs {
					items[i].DurationMs = durationMs
					changed = true
				}
			}
			if changed {
				m.markQueueDirtyLocked(room, memberID)
			}
		}
		for i := range room.master {
			if room.master[i].TrackID == trackID {
				room.master[i].DurationMs = durationMs
			}
		}
		if current := room.current; current != nil && current.item.TrackID == trackID && current.durationMs != durationMs {
			current.durationMs = durationMs
			current.item.DurationMs = durationMs
			m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
		}
	}
}

// TrackChanged is the library telling the rooms a song's source was settled:
// a loose match confirmed or turned down, or a source picked by hand. Every
// room holding the song updates its rows and says so, so the warning goes
// from every screen at once and, when the source itself changed, every member
// playing it loads it again.
func (m *Manager) TrackChanged(trackID uuid.UUID, unverified, sourceChanged bool) {
	m.mu.Lock()
	defer m.unlock()
	for _, id := range m.roomOrder {
		room, ok := m.rooms[id]
		if !ok || room.closed {
			continue
		}
		touched := map[string]bool{}
		mark := func(item *QueueItem) bool {
			if item.TrackID != trackID {
				return false
			}
			item.Unverified = unverified
			touched[item.AddedBy] = true
			return true
		}
		for member := range room.queues {
			for i := range room.queues[member] {
				mark(&room.queues[member][i])
			}
		}
		for i := range room.master {
			mark(&room.master[i])
		}
		onNow := room.current != nil && mark(&room.current.item)
		if len(touched) == 0 {
			continue
		}
		m.publishLocked(room, EventTrackUpdated, map[string]any{
			"trackId": trackID, "unverified": unverified, "sourceChanged": sourceChanged,
		})
		for member := range touched {
			if _, present := room.members[member]; present {
				m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, member))
			}
		}
		if onNow {
			if sourceChanged {
				// Nobody could play it until now, and some may have said so.
				room.current.unplayable = nil
			}
			m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
		}
	}
}

// recomputeMasterLocked rebuilds the order yet to come: every queued item the
// room has not reached, in the order each member is owed the next turn.
//
// A turn belongs to whoever waited longest: the member who last played longest
// ago goes first, and a member who has never played goes before everybody who
// has. Members whose turn is equally old - and all the never-played ones - fall
// back to join order.
//
// The song on is not part of it - it is playing, charged to its owner when it
// began - so a queue edit while it plays can only shape what comes after.
func recomputeMasterLocked(room *room) {
	inflight := ""
	if room.current != nil {
		inflight = room.current.item.ID
	}

	// The picks below simulate the turns to come, so they move a working copy
	// of the ledger; the room's own record moves only when a song begins.
	waited := make(map[string]int64, len(room.lastPlayedAtMs))
	var newest int64
	for member, at := range room.lastPlayedAtMs {
		waited[member] = at
		if at > newest {
			newest = at
		}
	}
	// A simulated turn is stamped newer than every real one, so the picks keep
	// their order among themselves. The stamp counts up from the newest real
	// last-play: real stamps are epoch milliseconds, so a fixed sentinel or a
	// small counter would sort a pick as if it were the oldest turn rather than
	// the newest.
	next := newest

	head := map[string]int{}
	master := make([]QueueItem, 0, 64)
	for {
		best, bestSlot := "", -1
		for slot, member := range room.order {
			if head[member] >= len(room.queues[member]) {
				continue
			}
			if best == "" || fairerLocked(member, slot, best, bestSlot, waited) {
				best, bestSlot = member, slot
			}
		}
		if best == "" {
			break
		}
		item := room.queues[best][head[best]]
		head[best]++
		if item.ID == inflight {
			continue // the song on: its turn is already in the ledger
		}
		master = append(master, item)
		next++
		waited[best] = next
	}
	room.master = master
}

// fairerLocked reports whether member a is owed the next turn over member b.
// The member whose last turn is older goes first; a never-played member's last
// turn reads as zero, so they go before everybody who has played. Equally old
// turns fall back to join order.
func fairerLocked(a string, aSlot int, b string, bSlot int, waited map[string]int64) bool {
	if waited[a] != waited[b] {
		return waited[a] < waited[b]
	}
	return aSlot < bSlot
}

// dropItemLocked removes one played item from its owner's queue. The play
// order needs no touch: the song on is not in it (see recomputeMasterLocked).
func dropItemLocked(room *room, item QueueItem) {
	if items, ok := room.queues[item.AddedBy]; ok {
		for i, queued := range items {
			if queued.ID == item.ID {
				room.queues[item.AddedBy] = append(items[:i], items[i+1:]...)
				break
			}
		}
	}
}

// Enqueue appends a track to the member's queue. A room with somebody
// listening starts playing it when it reaches the front of the play order.
func (m *Manager) Enqueue(ctx context.Context, roomID, memberID string, trackID uuid.UUID) (*Snapshot, error) {
	return m.EnqueueMany(ctx, roomID, memberID, []uuid.UUID{trackID})
}

// EnqueueMany appends a run of tracks to the member's own queue as one edit.
// A playlist added to a room is one change, not one per song: each song on its
// own costs a lock, a recompute of the mix, a queue event and a room snapshot
// back. The batch is all or nothing - an unknown track leaves the queue
// untouched.
func (m *Manager) EnqueueMany(ctx context.Context, roomID, memberID string, trackIDs []uuid.UUID) (*Snapshot, error) {
	// The rows are read before the lock is taken: a database read held under
	// the manager's mutex is every room waiting on it, and a queue of a dozen
	// songs was a dozen of them back to back.
	sources, readErr := m.loadQueueTracks(ctx, trackIDs)

	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if _, ok := room.members[memberID]; !ok {
		return nil, ErrMemberNotFound
	}
	if readErr != nil {
		return nil, readErr
	}
	if len(sources) == 0 {
		return m.snapshotLocked(room), nil
	}
	items := make([]QueueItem, 0, len(sources))
	for _, src := range sources {
		items = append(items, m.queueItemLocked(memberID, src))
	}
	room.queues[memberID] = append(room.queues[memberID], items...)
	m.touchedLocked(room)
	recomputeMasterLocked(room)
	m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, memberID))
	m.startIfListeningLocked(room)
	return m.snapshotLocked(room), nil
}

// Remove drops one queued item. A member edits their own queue; the host may
// edit anyone's.
func (m *Manager) Remove(roomID, memberID, itemID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}

	for _, owner := range room.order {
		items := room.queues[owner]
		for i, item := range items {
			if item.ID != itemID {
				continue
			}
			if err := m.checkQueueEditLocked(room, memberID, owner); err != nil {
				return nil, err
			}
			room.queues[owner] = append(items[:i], items[i+1:]...)
			m.touchedLocked(room)
			recomputeMasterLocked(room)
			m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, owner))
			return m.snapshotLocked(room), nil
		}
	}
	return nil, store.ErrNotFound
}

// Reorder rearranges one member's queue; itemIDs must be a permutation of it.
// A member edits their own queue; the host may edit anyone's.
func (m *Manager) Reorder(roomID, memberID string, itemIDs []string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if len(itemIDs) == 0 {
		return nil, ErrInvalidOrder
	}

	// The items name the queue they belong to.
	owner := ""
	for _, candidate := range room.order {
		for _, item := range room.queues[candidate] {
			if item.ID == itemIDs[0] {
				owner = candidate
			}
		}
	}
	if owner == "" {
		return nil, ErrInvalidOrder
	}
	items := room.queues[owner]
	if len(itemIDs) != len(items) {
		return nil, ErrInvalidOrder
	}
	if err := m.checkQueueEditLocked(room, memberID, owner); err != nil {
		return nil, err
	}

	byID := make(map[string]QueueItem, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	reordered := make([]QueueItem, 0, len(itemIDs))
	seen := make(map[string]bool, len(itemIDs))
	for _, id := range itemIDs {
		item, ok := byID[id]
		if !ok || seen[id] {
			return nil, ErrInvalidOrder
		}
		seen[id] = true
		reordered = append(reordered, item)
	}

	room.queues[owner] = reordered
	m.touchedLocked(room)
	recomputeMasterLocked(room)
	m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, owner))
	return m.snapshotLocked(room), nil
}

// Clear empties one member's queue — the caller's own, or any queue when the
// caller is the host.
func (m *Manager) Clear(roomID, memberID, targetMemberID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if _, ok := room.members[memberID]; !ok {
		return nil, ErrMemberNotFound
	}
	if targetMemberID == "" {
		targetMemberID = memberID
	}
	if targetMemberID != memberID && memberID != room.host {
		return nil, ErrForbidden
	}
	if _, ok := room.members[targetMemberID]; !ok {
		return nil, store.ErrNotFound
	}

	room.queues[targetMemberID] = []QueueItem{}
	m.touchedLocked(room)
	recomputeMasterLocked(room)
	m.publishLocked(room, EventQueueUpdated, queueDataLocked(room, targetMemberID))
	return m.snapshotLocked(room), nil
}

// beginLocked puts the next item of the play order on, running: the server is
// the room's clock, so a song starts when the room has one to play and stops
// only when somebody pauses it or the room runs out. Explicit skips and votes
// also use this path. The song leaves the order as it becomes the current one,
// and its member is charged for it in the fairness ledger. It reports whether
// it published the new current.
func (m *Manager) beginLocked(room *room) bool {
	if room.current != nil || len(room.master) == 0 {
		return false
	}
	item := room.master[0]
	room.master = room.master[1:]
	room.lastPlayedAtMs[item.AddedBy] = m.nowMsLocked()
	room.current = &playback{
		item:       item,
		votes:      map[string]float64{},
		atMs:       m.nowMsLocked(),
		durationMs: item.DurationMs,
		started:    true,
	}
	m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	return true
}

// startIfListeningLocked begins the room's first song when it has one to play,
// nothing on, and somebody listening. The tick does the same every beat; doing
// it here too keeps a room that was just filled from waiting a second for its
// own answer.
func (m *Manager) startIfListeningLocked(room *room) {
	if room.current != nil || len(room.master) == 0 {
		return
	}
	if !m.anyoneListeningLocked(room) {
		return
	}
	m.beginLocked(room)
}

// advanceLocked drops the current item as played and starts the next one. The
// item leaves its owner's queue and the play order, and that queue is marked
// for the next tick to republish: the advance is the server's own change, so
// the beat is where it is announced. It reports whether a playback view was
// published for the new state.
func (m *Manager) advanceLocked(room *room, reason, by string) bool {
	if room.current == nil {
		return false
	}
	current := room.current.item
	m.logger.Info("room: advance requested", "room", room.id, "reason", reason, "by", by,
		"track", current.TrackID, "position_ms", room.current.positionMs(m.nowMsLocked()))
	dropItemLocked(room, current)
	room.current = nil
	m.markQueueDirtyLocked(room, current.AddedBy)
	if m.beginLocked(room) {
		return true
	}
	m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	return true
}

// markQueueDirtyLocked remembers a queue the tick must republish. Only the
// server's own queue change goes this way; a member's edit announces itself the
// moment it is made.
func (m *Manager) markQueueDirtyLocked(room *room, memberID string) {
	if memberID == "" {
		return
	}
	if room.queueDirty == nil {
		room.queueDirty = map[string]bool{}
	}
	room.queueDirty[memberID] = true
}

// anyoneListeningLocked reports whether the room has anybody to play to.
//
// A live event socket is not the test, and was the wrong one: a socket blinks -
// a page reload, a laptop that slept, a proxy that hangs up, a browser that
// cannot hold a websocket at all - and a room that stops its clock because one
// dropped is a room that stops playing music to the people in it. On a real
// deployment with `requireLogin` set, a browser whose socket never registered
// left the room sitting at "nothing playing" with a full queue, for good.
//
// Membership is the durable fact: the grace after a socket closes is what
// removes a member, and an empty room is closed by that same path, so what is
// left is exactly "somebody is in this room". The clock runs while that holds.
func (m *Manager) anyoneListeningLocked(room *room) bool {
	return len(room.members) > 0
}

// Pause freezes the room position.
func (m *Manager) Pause(roomID, memberID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if err := m.checkControlLocked(room, memberID); err != nil {
		return nil, err
	}
	m.touchedLocked(room)
	current := room.current
	if current == nil || !current.started || current.paused {
		return nil, ErrNoPlayback
	}
	current.anchor = current.positionMs(m.nowMsLocked())
	current.atMs = m.nowMsLocked()
	current.paused = true
	m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	return m.snapshotLocked(room), nil
}

// Resume continues from the paused position.
func (m *Manager) Resume(roomID, memberID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if err := m.checkControlLocked(room, memberID); err != nil {
		return nil, err
	}
	m.touchedLocked(room)
	current := room.current
	if current == nil || (current.started && !current.paused) {
		return nil, ErrNoPlayback
	}
	current.atMs = m.nowMsLocked()
	current.started = true
	current.paused = false
	m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	return m.snapshotLocked(room), nil
}

// Seek moves the room position. Clients correct their drift with small seeks.
func (m *Manager) Seek(roomID, memberID string, positionMs int64) (*Snapshot, error) {
	if positionMs < 0 {
		return nil, ErrInvalidSeek
	}

	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if err := m.checkControlLocked(room, memberID); err != nil {
		return nil, err
	}
	m.touchedLocked(room)
	current := room.current
	if current == nil {
		return nil, ErrNoPlayback
	}

	// A seek is the one position move that leaves nothing else behind, so a
	// room whose songs keep ending early is a room somebody is seeking: say who
	// asked and where they put it.
	m.logger.Info("room: seek",
		"room", room.id, "by", memberID, "to_ms", positionMs,
		"was_ms", current.positionMs(m.nowMsLocked()), "duration_ms", current.durationMs)

	if current.durationMs > 0 && positionMs >= current.durationMs {
		// Seeking to the end is asking for the next song.
		m.advanceLocked(room, "seek", memberID)
		return m.snapshotLocked(room), nil
	}
	current.anchor = positionMs
	current.atMs = m.nowMsLocked()
	m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	return m.snapshotLocked(room), nil
}

// Skip advances past the current song.
func (m *Manager) Skip(roomID, memberID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if err := m.checkControlLocked(room, memberID); err != nil {
		return nil, err
	}
	m.touchedLocked(room)
	if room.current == nil {
		return nil, ErrNoPlayback
	}
	m.advanceLocked(room, "skipped", memberID)
	return m.snapshotLocked(room), nil
}

// Vote records a member's score and applies the skip rule. Automatic saved
// ratings opt into skip evaluation through autoSkip; manual votes always do.
func (m *Manager) Vote(ctx context.Context, roomID, memberID string, score float64, autoSkip ...bool) (*Snapshot, error) {
	if score < 0.1 || score > 5.0 || math.Abs(score*10-math.Round(score*10)) > 1e-9 {
		return nil, ErrInvalidVote
	}
	m.mu.Lock()
	room, err := m.roomLocked(roomID)
	if err != nil {
		m.unlock()
		return nil, err
	}
	member, ok := room.members[memberID]
	if !ok {
		m.unlock()
		return nil, ErrMemberNotFound
	}
	current := room.current
	if current == nil {
		m.unlock()
		return nil, ErrNoPlayback
	}
	current.votes[memberID] = score
	// A vote a member pressed always counts towards a skip. One cast for them
	// from a saved rating (the caller says which by passing autoSkip at all)
	// counts only when the host has turned that on for the room: it is the
	// room's setting, not something each client decides for everybody.
	shouldEvaluateSkip := true
	if len(autoSkip) > 0 {
		shouldEvaluateSkip = room.autoSkip
	}
	skip := shouldEvaluateSkip && m.shouldSkipLocked(room, current)
	trackID := current.item.TrackID
	if skip {
		m.advanceLocked(room, "votes", memberID)
	} else {
		m.publishLocked(room, EventPlayback, m.playbackDataLocked(room))
	}
	snapshot := m.snapshotLocked(room)
	m.unlock()
	m.persistVote(ctx, store.Vote{RoomID: roomID, TrackID: trackID, MemberID: memberID, UserID: member.UserID, Score: score})
	return snapshot, nil
}

// shouldSkipLocked applies the skip rule: enough voters, enough of the room,
// and a mean below the threshold.
func (m *Manager) shouldSkipLocked(room *room, current *playback) bool {
	rules := m.cfg.ListenTogether
	if len(current.votes) < rules.MinVotersForSkip {
		return false
	}
	// The room is the people here: somebody away cannot vote, and counting
	// them would let a phone that dropped off veto every skip.
	if here := m.presentLocked(room); here > 0 {
		fraction := float64(len(current.votes)) / float64(here)
		if fraction < rules.VoterFractionForSkip {
			return false
		}
	}
	return meanScore(current.votes) < rules.SkipThreshold
}

func (m *Manager) persistVote(ctx context.Context, vote store.Vote) {
	if err := m.store.SaveVote(ctx, &vote); err != nil {
		m.logger.Warn("room: persist vote", "room", vote.RoomID, "track", vote.TrackID, "error", err)
	}
}

// roomLocked finds an open room.
// Settings are what a host may change about a room once it exists. A nil field
// is left as it is.
type Settings struct {
	Controls    *Controls `json:"controls,omitempty"`
	AutoSkip    *bool     `json:"autoSkip,omitempty"`
	Mode        *Mode     `json:"mode,omitempty"`
	CrossfadeMs *int64    `json:"crossfadeMs,omitempty"`
	FadeOutMs   *int64    `json:"fadeOutMs,omitempty"`
}

// UpdateSettings changes who may drive the room and whether saved ratings may
// skip a song. Only the host may: these are the room's rules, and under
// host-controls nobody else could be allowed to hand themselves the transport.
func (m *Manager) UpdateSettings(roomID, memberID string, settings Settings) (*Snapshot, error) {
	if settings.Controls != nil && *settings.Controls != ControlsHost && *settings.Controls != ControlsEveryone {
		return nil, ErrInvalidControl
	}
	if settings.Mode != nil && !validMode(*settings.Mode) {
		return nil, ErrInvalidMode
	}
	if settings.CrossfadeMs != nil && (*settings.CrossfadeMs < 0 || *settings.CrossfadeMs > MaxCrossfadeMs) {
		return nil, ErrInvalidFade
	}
	if settings.FadeOutMs != nil && (*settings.FadeOutMs < 0 || *settings.FadeOutMs > MaxCrossfadeMs) {
		return nil, ErrInvalidFade
	}
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if _, ok := room.members[memberID]; !ok {
		return nil, ErrMemberNotFound
	}
	if memberID != room.host {
		return nil, ErrForbidden
	}
	m.touchedLocked(room)
	changed := false
	modeChanged := settings.Mode != nil && *settings.Mode != room.mode
	if modeChanged {
		room.mode = *settings.Mode
		changed = true
	}
	if settings.Controls != nil && *settings.Controls != room.controls {
		room.controls = *settings.Controls
		changed = true
	}
	if settings.AutoSkip != nil && *settings.AutoSkip != room.autoSkip {
		room.autoSkip = *settings.AutoSkip
		changed = true
	}
	if settings.CrossfadeMs != nil && *settings.CrossfadeMs != room.crossfadeMs {
		room.crossfadeMs = *settings.CrossfadeMs
		changed = true
	}
	if settings.FadeOutMs != nil && *settings.FadeOutMs != room.fadeOutMs {
		room.fadeOutMs = *settings.FadeOutMs
		changed = true
	}
	if changed {
		m.logger.Info("room settings changed", "room", room.id, "by", memberID,
			"controls", room.controls, "auto_skip", room.autoSkip, "mode", room.mode, "crossfade_ms", room.crossfadeMs, "fade_out_ms", room.fadeOutMs)
		m.publishLocked(room, EventRoomUpdated, map[string]any{
			"controls": room.controls, "autoSkip": room.autoSkip, "mode": room.mode, "crossfadeMs": room.crossfadeMs,
			"fadeOutMs": room.fadeOutMs,
		})
	}
	if modeChanged && room.mode != ModeHybrid {
		// A speaker room or a remote room is one answer for everybody, so the
		// people already in it are moved to it: their devices mute or unmute to
		// match. A hybrid room leaves everybody as they are - they have already
		// said, or are about to be asked.
		for _, id := range room.order {
			member, ok := room.members[id]
			if !ok {
				continue
			}
			before := *member
			member.Place, member.Keep = "", ""
			settleMember(room.mode, member, false)
			if before.Place != member.Place || before.Keep != member.Keep {
				m.publishLocked(room, EventMemberUpdated, map[string]any{"member": *member, "memberCount": len(room.members)})
			}
		}
	}
	return m.snapshotLocked(room), nil
}

// Unplayable records that a member's client could not fetch the song that is
// on, and moves the room on once that is true of everybody in it.
//
// The room's clock runs whether or not anyone has the file, so a song no
// provider will hand over used to be its whole length of silence. One member
// failing is not a reason to take the song from the others, who may be hearing
// it fine; all of them failing is nobody listening. A report about a song the
// room has already left is late, not wrong, and changes nothing.
func (m *Manager) Unplayable(roomID, memberID, itemID string) (*Snapshot, error) {
	m.mu.Lock()
	defer m.unlock()

	room, err := m.roomLocked(roomID)
	if err != nil {
		return nil, err
	}
	if _, ok := room.members[memberID]; !ok {
		return nil, ErrMemberNotFound
	}
	current := room.current
	if current == nil || current.item.ID != itemID {
		return m.snapshotLocked(room), nil
	}
	if current.unplayable == nil {
		current.unplayable = map[string]bool{}
	}
	if !current.unplayable[memberID] {
		current.unplayable[memberID] = true
		m.logger.Info("room: a member cannot play the song", "room", room.id, "member", memberID,
			"track", current.item.TrackID, "of", len(room.members), "failed", len(current.unplayable))
	}
	if m.nobodyCanPlayLocked(room) {
		m.advanceLocked(room, "unplayable", memberID)
	}
	return m.snapshotLocked(room), nil
}

// nobodyCanPlayLocked reports whether every member in the room has said they
// cannot play the song that is on.
func (m *Manager) nobodyCanPlayLocked(room *room) bool {
	current := room.current
	if current == nil || len(current.unplayable) == 0 || m.presentLocked(room) == 0 {
		return false
	}
	// Somebody away says nothing either way, so it is the people here who
	// decide.
	for memberID, member := range room.members {
		if !member.Away && !current.unplayable[memberID] {
			return false
		}
	}
	return true
}

func (m *Manager) roomLocked(roomID string) (*room, error) {
	room, ok := m.rooms[roomID]
	if !ok {
		return nil, ErrRoomNotFound
	}
	return room, nil
}

// checkControlLocked enforces the room's control policy.
func (m *Manager) checkControlLocked(room *room, memberID string) error {
	if _, ok := room.members[memberID]; !ok {
		return ErrMemberNotFound
	}
	if room.controls == ControlsHost && memberID != room.host {
		return ErrForbidden
	}
	return nil
}

// checkQueueEditLocked enforces queue ownership: a member edits their own
// queue, the host may edit anyone's. Control policies govern playback, not
// what each member has queued.
func (m *Manager) checkQueueEditLocked(room *room, memberID, ownerID string) error {
	if _, ok := room.members[memberID]; !ok {
		return ErrMemberNotFound
	}
	if ownerID != memberID && memberID != room.host {
		return ErrForbidden
	}
	return nil
}

// queueDataLocked renders what a queue edit changed: the edited member's own
// queue, and the room's play order.
//
// The order travels with it because the order is the server's to know. A client
// that works it out for itself from the member queues and the join order can
// come out with a different answer the moment a queue is edited - one of them
// plays a song while the room plays another, and each pulls the other - so every
// change carries the list, the same one the snapshot carries.
func queueDataLocked(room *room, changed string) map[string]any {
	data := map[string]any{
		"memberId": changed,
		"master":   append([]QueueItem(nil), room.master...),
	}
	if _, present := room.members[changed]; !present {
		// They left: the client drops the queue rather than replacing it, and
		// the order they were part of has changed with them.
		data["gone"] = true
		return data
	}
	data["memberQueue"] = append([]QueueItem(nil), room.queues[changed]...)
	return data
}

// playbackDataLocked is the payload of a playback event: the whole current
// state, or a null current when the room has gone idle. Clients replace their
// current wholesale, so one event type carries start, pause, resume, seek,
// vote and advance.
func (m *Manager) playbackDataLocked(room *room) map[string]any {
	return map[string]any{"current": m.viewLocked(room, m.nowMsLocked())}
}

// closeRoomLocked forgets a room nobody is in.
func (m *Manager) closeRoomLocked(room *room, reason string) {
	delete(m.rooms, room.id)
	m.roomOrder = removeString(m.roomOrder, room.id)
	// A closed room is one the tick leaves alone from now on.
	room.closed = true
	var data any
	if reason != "" {
		data = map[string]any{"reason": reason}
	}
	m.publishLocked(room, EventRoomClosed, data)
	m.logger.Info("room closed", "room", room.id)
}

// publishLocked announces a room change. It is the one funnel every change goes
// through, so a room's seq counts every event and a client can tell a missed one
// from a stream that is simply quiet.
//
// The event is queued rather than sent: the caller holds mu, and the send is
// left to drain once the lock is released (see unlock). The seq is stamped here
// so it still counts every event in the order the room made them.
func (m *Manager) publishLocked(room *room, eventType EventType, data any) {
	room.seq++
	m.outbox = append(m.outbox, Event{
		Type:   eventType,
		RoomID: room.id,
		Seq:    room.seq,
		AtMs:   m.nowMsLocked(),
		Data:   data,
	})
}

// unlock releases the manager's lock and then sends whatever events were
// published while it was held. Every path that publishes ends by unlocking, so
// the fan-out happens outside the critical section: a room handler waits on mu,
// and a subscriber's channel write must not stand between the tick and every
// handler once a second.
func (m *Manager) unlock() {
	m.mu.Unlock()
	m.drain()
}

// drain sends the queued events. It takes one event at a time under the lock
// and sends it without it, so a burst does not hold the lock for the whole
// fan-out. sendMu keeps one drain at a time, and each takes the head of the
// queue, so events reach subscribers in the order their seq was assigned no
// matter which caller does the draining.
func (m *Manager) drain() {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	for {
		m.mu.Lock()
		if len(m.outbox) == 0 {
			m.mu.Unlock()
			return
		}
		event := m.outbox[0]
		m.outbox = m.outbox[1:]
		if len(m.outbox) == 0 {
			m.outbox = nil
		}
		m.mu.Unlock()
		m.bus.Publish(event)
	}
}

// snapshotLocked renders the room for clients.
func (m *Manager) snapshotLocked(room *room) *Snapshot {
	nowMs := m.nowMsLocked()

	queues := make(map[string][]QueueItem, len(room.queues))
	for memberID, items := range room.queues {
		queues[memberID] = append([]QueueItem(nil), items...)
	}
	snapshot := &Snapshot{
		ID:          room.id,
		Name:        room.name,
		Host:        room.host,
		Controls:    room.controls,
		Mode:        room.mode,
		AutoSkip:    room.autoSkip,
		CrossfadeMs: room.crossfadeMs,
		FadeOutMs:   room.fadeOutMs,
		CreatedAtMs: room.createdAtMs,
		Members:     make([]Member, 0, len(room.order)),
		MemberCount: len(room.members),
		HasPassword: room.password != "",
		Queues:      queues,
		MasterQueue: append([]QueueItem(nil), room.master...),
		ServerNowMs: nowMs,
		Seq:         room.seq,
		Skip: SkipRules{
			SkipThreshold:        m.cfg.ListenTogether.SkipThreshold,
			MinVotersForSkip:     m.cfg.ListenTogether.MinVotersForSkip,
			VoterFractionForSkip: m.cfg.ListenTogether.VoterFractionForSkip,
		},
	}
	for _, memberID := range room.order {
		if member, ok := room.members[memberID]; ok {
			seen := *member
			seen.Devices = m.connections[memberID]
			snapshot.Members = append(snapshot.Members, seen)
			if room.owner != "" && ownerIdentity(*member) == room.owner {
				snapshot.Owner = memberID
			}
		}
	}
	snapshot.Current = m.viewLocked(room, nowMs)
	return snapshot
}

// viewLocked renders the current song, or nil when nothing is playing.
func (m *Manager) viewLocked(room *room, nowMs int64) *PlaybackView {
	current := room.current
	if current == nil {
		return nil
	}
	votes := make(map[string]float64, len(current.votes))
	for memberID, score := range current.votes {
		votes[memberID] = score
	}
	return &PlaybackView{
		Item:       current.item,
		PositionMs: current.positionMs(nowMs),
		AtMs:       nowMs,
		Started:    current.started,
		Paused:     current.paused,
		DurationMs: current.durationMs,
		Votes:      votes,
		MeanScore:  meanScore(current.votes),
	}
}

func meanScore(votes map[string]float64) float64 {
	if len(votes) == 0 {
		return 0
	}
	var sum float64
	for _, score := range votes {
		sum += score
	}
	return sum / float64(len(votes))
}

func removeString(values []string, target string) []string {
	out := values[:0]
	for _, value := range values {
		if value != target {
			out = append(out, value)
		}
	}
	return out
}
