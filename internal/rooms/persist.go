package rooms

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Rooms live in memory, and a restart used to end every one of them: a deploy
// in the middle of an evening was everybody's queue gone and the bot opening a
// fresh room. The manager now writes its rooms to a file when it closes (and
// once a minute, in case it never gets to), and reads them back when it starts.
// The people in them come back as away, as anybody whose connection dropped
// does, and are here again the moment their page or the bot reconnects - which
// they do by themselves, into a room with the same id, queue and song.

// saveEvery is how often the rooms are written while the server runs, so a
// crash costs at most this much of the queue rather than all of it.
const saveEvery = time.Minute

// savedFormat is the file's version; a file of another version is ignored.
const savedFormat = 1

type savedRooms struct {
	Version   int         `json:"version"`
	SavedAtMs int64       `json:"savedAtMs"`
	Rooms     []savedRoom `json:"rooms"`
}

type savedRoom struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Host        string   `json:"host"`
	Controls    Controls `json:"controls"`
	Mode        Mode     `json:"mode"`
	AutoSkip    bool     `json:"autoSkip,omitempty"`
	CrossfadeMs *int64   `json:"crossfadeMs,omitempty"`
	FadeOutMs   *int64   `json:"fadeOutMs,omitempty"`
	Password    string   `json:"password,omitempty"`
	CreatedAtMs int64    `json:"createdAtMs"`
	Owner       string   `json:"owner,omitempty"`
	OwnerName   string   `json:"ownerName,omitempty"`

	Members        []savedMember          `json:"members"`
	Order          []string               `json:"order"`
	Queues         map[string][]QueueItem `json:"queues"`
	Master         []QueueItem            `json:"master"`
	Current        *savedPlayback         `json:"current,omitempty"`
	LastPlayedAtMs map[string]int64       `json:"lastPlayedAtMs,omitempty"`
	Seq            int64                  `json:"seq"`
}

type savedMember struct {
	Member
	AwaySinceMs int64 `json:"awaySinceMs,omitempty"`
}

type savedPlayback struct {
	Item       QueueItem          `json:"item"`
	Votes      map[string]float64 `json:"votes,omitempty"`
	PositionMs int64              `json:"positionMs"`
	Started    bool               `json:"started"`
	Paused     bool               `json:"paused"`
	DurationMs int64              `json:"durationMs"`
}

// PersistTo reads back the rooms saved at path, and from then on saves them
// there: once a minute while the clock runs, and when the manager closes. A
// file that is missing is a server with no rooms to bring back; one that is
// too old to matter, or unreadable, is left out and said in the log. Call it
// before Start and before the server takes requests.
func (m *Manager) PersistTo(path string) error {
	m.mu.Lock()
	defer m.unlock()
	m.savePath = path
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("rooms: read %s: %w", path, err)
	}
	var saved savedRooms
	if err := json.Unmarshal(raw, &saved); err != nil {
		m.logger.Warn("rooms: the saved rooms could not be read; starting without them", "path", path, "error", err)
		return nil
	}
	if saved.Version != savedFormat {
		m.logger.Warn("rooms: the saved rooms are another version; starting without them",
			"path", path, "version", saved.Version)
		return nil
	}
	nowMs := m.nowMsLocked()
	// A save older than the empty-room window is rooms that would have closed
	// anyway with nobody able to be in them.
	if age := time.Duration(nowMs-saved.SavedAtMs) * time.Millisecond; age >= m.nobodyHereAfter {
		m.logger.Info("rooms: the saved rooms are too old to bring back", "age", age.Round(time.Minute).String())
		return nil
	}
	for _, s := range saved.Rooms {
		if _, exists := m.rooms[s.ID]; exists || s.ID == "" || len(s.Members) == 0 {
			continue
		}
		m.rooms[s.ID] = restoredRoom(s, nowMs)
		m.roomOrder = append(m.roomOrder, s.ID)
	}
	m.logger.Info("rooms: brought back after a restart", "rooms", len(m.roomOrder))
	return nil
}

// StopPersisting forgets the file PersistTo named: nothing is saved there
// again by this manager, on its clock or when it closes.
func (m *Manager) StopPersisting() {
	m.mu.Lock()
	defer m.unlock()
	m.savePath = ""
}

// restoredRoom rebuilds one room. Nobody is connected yet, so everybody is
// away until their socket opens; somebody who was already away keeps the time
// they went, so the policies that wait on it are not given a fresh start. The
// song carries on from where it was when the server stopped: the restart is
// not something anybody should miss a minute of the song for.
func restoredRoom(s savedRoom, nowMs int64) *room {
	r := &room{
		id:             s.ID,
		name:           s.Name,
		host:           s.Host,
		controls:       s.Controls,
		mode:           s.Mode,
		autoSkip:       s.AutoSkip,
		crossfadeMs:    DefaultCrossfadeMs,
		fadeOutMs:      DefaultFadeOutMs,
		password:       s.Password,
		createdAtMs:    s.CreatedAtMs,
		owner:          s.Owner,
		ownerName:      s.OwnerName,
		members:        make(map[string]*Member, len(s.Members)),
		order:          append([]string(nil), s.Order...),
		queues:         make(map[string][]QueueItem, len(s.Queues)),
		master:         append([]QueueItem(nil), s.Master...),
		lastPlayedAtMs: make(map[string]int64, len(s.LastPlayedAtMs)),
		idleSinceMs:    nowMs,
		seq:            s.Seq,
	}
	if s.CrossfadeMs != nil {
		r.crossfadeMs = *s.CrossfadeMs
		// A room saved before the fade-out was its own setting faded out
		// over half its crossfade.
		r.fadeOutMs = *s.CrossfadeMs / 2
	}
	if s.FadeOutMs != nil {
		r.fadeOutMs = *s.FadeOutMs
	}
	for _, saved := range s.Members {
		member := saved.Member
		member.Devices = 0
		member.awaySinceMs = saved.AwaySinceMs
		if !member.Away || member.awaySinceMs == 0 {
			member.awaySinceMs = nowMs
		}
		member.Away = true
		r.members[member.ID] = &member
	}
	// The order names exactly the members there are.
	kept := r.order[:0]
	for _, id := range r.order {
		if _, ok := r.members[id]; ok {
			kept = append(kept, id)
		}
	}
	r.order = kept
	for id := range r.members {
		r.queues[id] = append([]QueueItem{}, s.Queues[id]...)
	}
	for id, at := range s.LastPlayedAtMs {
		r.lastPlayedAtMs[id] = at
	}
	if _, ok := r.members[r.host]; !ok && len(r.order) > 0 {
		r.host = r.order[0]
	}
	if c := s.Current; c != nil {
		votes := make(map[string]float64, len(c.Votes))
		for id, score := range c.Votes {
			votes[id] = score
		}
		r.current = &playback{
			item:       c.Item,
			votes:      votes,
			anchor:     c.PositionMs,
			atMs:       nowMs,
			started:    c.Started,
			paused:     c.Paused,
			durationMs: c.DurationMs,
			unplayable: map[string]bool{},
		}
	}
	return r
}

// savedLocked is every open room as the file keeps it.
func (m *Manager) savedLocked(nowMs int64) savedRooms {
	out := savedRooms{Version: savedFormat, SavedAtMs: nowMs, Rooms: []savedRoom{}}
	for _, id := range m.roomOrder {
		r, ok := m.rooms[id]
		if !ok || r.closed {
			continue
		}
		s := savedRoom{
			ID: r.id, Name: r.name, Host: r.host, Controls: r.controls, Mode: r.mode,
			AutoSkip: r.autoSkip, Password: r.password, CreatedAtMs: r.createdAtMs,
			CrossfadeMs: &r.crossfadeMs,
			FadeOutMs:   &r.fadeOutMs,
			Owner:       r.owner, OwnerName: r.ownerName,
			Order:          append([]string(nil), r.order...),
			Queues:         make(map[string][]QueueItem, len(r.queues)),
			Master:         append([]QueueItem(nil), r.master...),
			LastPlayedAtMs: make(map[string]int64, len(r.lastPlayedAtMs)),
			Seq:            r.seq,
		}
		for _, memberID := range r.order {
			member, ok := r.members[memberID]
			if !ok {
				continue
			}
			copied := *member
			copied.Devices = 0
			s.Members = append(s.Members, savedMember{Member: copied, AwaySinceMs: member.awaySinceMs})
		}
		for memberID, items := range r.queues {
			s.Queues[memberID] = append([]QueueItem{}, items...)
		}
		for memberID, at := range r.lastPlayedAtMs {
			s.LastPlayedAtMs[memberID] = at
		}
		if c := r.current; c != nil {
			votes := make(map[string]float64, len(c.votes))
			for memberID, score := range c.votes {
				votes[memberID] = score
			}
			s.Current = &savedPlayback{
				Item: c.item, Votes: votes, PositionMs: c.positionMs(nowMs),
				Started: c.started, Paused: c.paused, DurationMs: c.durationMs,
			}
		}
		out.Rooms = append(out.Rooms, s)
	}
	return out
}

// save writes the rooms to the file PersistTo named, if it named one. The
// state is taken under the lock and written outside it; the write goes to a
// temporary file first, so a crash mid-write leaves the last good save. The
// file holds room passwords, so only the server may read it.
func (m *Manager) save() {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	path := m.savePath
	var state savedRooms
	if path != "" {
		state = m.savedLocked(m.nowMsLocked())
	}
	m.unlock()
	if path == "" {
		return
	}
	raw, err := json.Marshal(state)
	if err != nil {
		m.logger.Warn("rooms: could not save the rooms", "error", err)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rooms-*.json")
	if err != nil {
		m.logger.Warn("rooms: could not save the rooms", "error", err)
		return
	}
	defer os.Remove(tmp.Name()) // a no-op once it has been renamed into place
	if _, err := tmp.Write(raw); err == nil {
		err = tmp.Chmod(0o600)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		m.logger.Warn("rooms: could not save the rooms", "error", err)
	}
}
