// Package rooms implements Listen Together around a simple contract: each
// member has a queue, the room mixes those queues, and the server holds the
// song and the time.
//
// The Manager runs one clock for every room: it advances past finished songs
// and republishes the anchored position about once a second, so any client can
// compare its own player to the room's time and correct itself. Clients follow
// that signal rather than a host's player; the host keeps only its authority
// over playback commands. Votes and explicit transport commands still skip a
// song.
//
// Clients load a different song on change and seek the same song only when
// drift is greater than two seconds.
package rooms

import (
	"sync"
	"time"
)

// EventType identifies a room event.
type EventType string

// Room events. Clients follow the room, so every state change is announced.
const (
	EventMemberJoined EventType = "member_joined"
	EventMemberLeft   EventType = "member_left"
	EventHostChanged  EventType = "host_changed"
	EventQueueUpdated EventType = "queue_updated"
	EventPlayback     EventType = "playback"
	EventRoomClosed   EventType = "room_closed"
	// EventRoomUpdated carries the settings a host changed: who may drive, and
	// whether saved ratings may skip a song.
	EventRoomUpdated EventType = "room_updated"
	// EventMemberUpdated carries a member who is still in the room and has
	// changed: gone away with songs queued, or come back.
	EventMemberUpdated EventType = "member_updated"
	// EventTrackUpdated says a song in the room has a different source, or
	// that its loose match was confirmed: a client playing it loads it again
	// when the source changed, and takes the warning off it either way.
	EventTrackUpdated EventType = "track_updated"
)

// Event is one room state change, sent to every subscriber of that room.
//
// Seq is per-room and counts every event the room published. A client that sees
// a gap missed events (the bus drops them rather than stall the room) and
// refetches the snapshot, which is the resync path.
//
// The payloads are small on purpose, and the play order travels with the event
// that changed it:
//
//   - queue_updated carries {memberId, memberQueue, master} - one member's
//     queue (or {memberId, gone: true} when they left) and the room's play
//     order yet to come, the same list the snapshot carries. The server is the
//     order's only author: the rule is who waited longest - the member whose
//     last turn is oldest goes first, a member who has never had one before
//     everybody who has, and equally old turns by join order - and a client
//     renders that list rather than deriving one, so it cannot advance to a
//     song the server never chose.
//   - playback carries {current}, the whole current-state view or null when the
//     room is idle. The Manager publishes it on every change and once a second
//     as the room's heartbeat, so a client that missed an event is corrected by
//     the next one. It carries no order: nothing in that beat changes one.
//   - when the room advances off a song, the played item leaves its owner's
//     queue and the play order, so that queue is republished with the fresh
//     order beside it.
type Event struct {
	Type   EventType `json:"type"`
	RoomID string    `json:"roomId"`
	Seq    int64     `json:"seq"`
	AtMs   int64     `json:"atMs"`
	Data   any       `json:"data,omitempty"`
}

// subscriberBuffer is how many events a slow client may fall behind before
// events are dropped for it; it re-syncs from a snapshot when that happens.
const subscriberBuffer = 128

// Bus fans room events out to subscribers (WebSocket connections).
type Bus struct {
	mu     sync.RWMutex
	nextID int
	subs   map[int]*subscription
}

// subscription is one subscriber's channel. room is the one room it wants, or
// empty for every room; a connection names its own room so another room's
// heartbeat never lands in its buffer and costs it one of its own events.
type subscription struct {
	ch   chan Event
	room string
}

// NewBus returns an empty event bus.
func NewBus() *Bus {
	return &Bus{subs: make(map[int]*subscription)}
}

// Subscribe returns a channel of every room's events and a cancel function.
func (b *Bus) Subscribe() (<-chan Event, func()) { return b.subscribe("") }

// SubscribeRoom returns a channel of one room's events and a cancel function.
// Events of any other room are left out at the source, so a subscriber's buffer
// is spent only on what it asked for.
func (b *Bus) SubscribeRoom(roomID string) (<-chan Event, func()) {
	return b.subscribe(roomID)
}

func (b *Bus) subscribe(roomID string) (<-chan Event, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID
	b.nextID++
	ch := make(chan Event, subscriberBuffer)
	b.subs[id] = &subscription{ch: ch, room: roomID}
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if sub, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(sub.ch)
		}
	}
}

// Publish delivers e to every subscriber it belongs to without blocking: a
// subscriber that cannot keep up misses events rather than stalling the room.
func (b *Bus) Publish(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, sub := range b.subs {
		if sub.room != "" && sub.room != e.RoomID {
			continue
		}
		select {
		case sub.ch <- e:
		default: // full: this subscriber falls behind and resyncs from a snapshot
		}
	}
}

// Clock stamps room state. It is replaceable in tests, which hold time still
// and call tick directly rather than wait for a real second to pass.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
