package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/rooms"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// memberHeader carries a guest's room member id. Authenticated users are
// identified by their account instead.
const memberHeader = "X-Member-Id"

type createRoomRequest struct {
	Name     string         `json:"name"`
	Controls rooms.Controls `json:"controls"`
	Password string         `json:"password"`
	// Mode is what kind of gathering it is; hybrid when left out.
	Mode rooms.Mode `json:"mode"`
	// Keep is what becomes of the host's own queued songs when they go.
	Keep rooms.Keep `json:"keep"`
}

type joinRoomRequest struct {
	Password string `json:"password"`
	// Place and Keep are what the member says about themselves as they come
	// in: a client that already asked, or is coming back, says so here rather
	// than in a second request.
	Place rooms.Place `json:"place"`
	Keep  rooms.Keep  `json:"keep"`
}

type roomResponse struct {
	Room     *rooms.Snapshot `json:"room"`
	MemberID string          `json:"memberId"`
}

type queueRequest struct {
	TrackID  string   `json:"trackId"`
	TrackIDs []string `json:"trackIds"`
}

// maxEnqueueBatch bounds one add. The room lock is held while the tracks are
// read, so a runaway batch would stall every member of the room.
const maxEnqueueBatch = 500

type reorderRequest struct {
	ItemIDs []string `json:"itemIds"`
}

type seekRequest struct {
	PositionMs int64 `json:"positionMs"`
}

type unplayableRequest struct {
	ItemID string `json:"itemId"`
}

type voteRequest struct {
	Score    float64 `json:"score"`
	AutoSkip *bool   `json:"autoSkip,omitempty"`
}

// callerMember builds the member identity for a room command. Authenticated
// callers are their account; guests carry their member id in a header.
func (s *Server) callerMember(r *http.Request, allowNew bool) (rooms.Member, bool) {
	if user := s.currentUser(r); user != nil {
		id := user.ID
		return rooms.Member{
			ID: id.String(), UserID: &id, Name: memberName(user),
			IconURL: user.IconURL, IconVersion: user.IconVersion,
		}, true
	}
	if id := r.Header.Get(memberHeader); id != "" {
		// An account's member id is its user id, and every room snapshot
		// publishes it. Claimed without that account's token it is somebody
		// else's name, not a guest's: refused, rather than letting anybody who
		// has seen a room skip, pause or empty the queue as its host.
		if s.namesAccount(r, id) {
			return rooms.Member{}, false
		}
		return rooms.Member{ID: id, Name: r.Header.Get("X-Member-Name")}, true
	}
	if allowNew {
		return rooms.Member{ID: uuid.NewString(), Name: r.Header.Get("X-Member-Name")}, true
	}
	return rooms.Member{}, false
}

// namesAccount reports whether a member id is a registered account's: what a
// guest may never present itself as.
func (s *Server) namesAccount(r *http.Request, id string) bool {
	userID, err := uuid.Parse(id)
	if err != nil {
		return false
	}
	_, err = s.store.User(r.Context(), userID)
	return err == nil
}

// guestMemberID is the member a browser joined as, when this request is that
// same browser arriving as its account instead. It is empty for a guest - who
// is its own member - and for a client that never carried a member id.
func guestMemberID(r *http.Request, member rooms.Member) string {
	if member.UserID == nil {
		return ""
	}
	id := r.Header.Get(memberHeader)
	if id == "" || id == member.ID {
		return ""
	}
	return id
}

// memberName is what a room shows for somebody: the display name they chose,
// which is the name people know them by, rather than the handle they sign in
// with.
func memberName(user *store.User) string {
	if name := strings.TrimSpace(user.DisplayName); name != "" {
		return name
	}
	return user.Username
}

// handleRoomCreate makes a room, with the caller as its host.
func (s *Server) handleRoomCreate(w http.ResponseWriter, r *http.Request) {
	var req createRoomRequest
	if r.ContentLength > 0 && !decodeJSON(w, r, &req) {
		return
	}
	member, ok := s.callerMember(r, true)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	member.Keep = req.Keep
	room, err := s.rooms.CreateRoom(rooms.CreateOptions{
		Name: req.Name, Controls: req.Controls, Password: req.Password, Mode: req.Mode,
	}, member)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, roomResponse{Room: room, MemberID: member.ID})
}

// viewerID is who is asking about a room, for what a password room shows them:
// the account, or the guest's own member id, or nobody.
func (s *Server) viewerID(r *http.Request) string {
	if member, ok := s.callerMember(r, false); ok {
		return member.ID
	}
	return ""
}

// The list shows every room, and a password room shows outsiders only that it
// is there: who is in it and what it is playing is for the people it let in.
func (s *Server) handleRoomList(w http.ResponseWriter, r *http.Request) {
	viewer := s.viewerID(r)
	list := s.rooms.List()
	for i := range list {
		if !s.rooms.OpenTo(list[i].ID, viewer) {
			list[i] = list[i].Redacted()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rooms": list})
}

func (s *Server) handleRoomGet(w http.ResponseWriter, r *http.Request) {
	room, err := s.rooms.Get(r.PathValue("roomId"))
	if err != nil {
		writeRoomError(w, err)
		return
	}
	if !s.rooms.OpenTo(room.ID, s.viewerID(r)) {
		redacted := room.Redacted()
		room = &redacted
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) handleRoomJoin(w http.ResponseWriter, r *http.Request) {
	var req joinRoomRequest
	if r.ContentLength > 0 && !decodeJSON(w, r, &req) {
		return
	}
	member, ok := s.callerMember(r, true)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	// A signed-in caller is its account, which is a different member id from the
	// one the browser joined as: name that one so the account takes its place
	// rather than sitting beside it.
	member.Place, member.Keep = req.Place, req.Keep
	room, err := s.rooms.Join(r.PathValue("roomId"), member, req.Password, guestMemberID(r, member))
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, roomResponse{Room: room, MemberID: member.ID})
}

func (s *Server) handleRoomLeave(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	if _, err := s.rooms.Leave(r.PathValue("roomId"), member.ID); err != nil {
		writeRoomError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRoomEnd ends the room for everybody in it, for its host.
func (s *Server) handleRoomEnd(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	if err := s.rooms.End(r.PathValue("roomId"), member.ID); err != nil {
		writeRoomError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRoomKick takes a member out of the room, for the host.
func (s *Server) handleRoomKick(w http.ResponseWriter, r *http.Request) {
	s.roomCommand(w, r, func(roomID, memberID string) (*rooms.Snapshot, error) {
		return s.rooms.Kick(roomID, memberID, r.PathValue("memberId"))
	})
}

// handleRoomMe changes what the caller says about themselves in a room: where
// they are listening from, and what becomes of their songs when they go.
func (s *Server) handleRoomMe(w http.ResponseWriter, r *http.Request) {
	var req rooms.MemberSettings
	if !decodeJSON(w, r, &req) {
		return
	}
	s.roomCommand(w, r, func(roomID, memberID string) (*rooms.Snapshot, error) {
		return s.rooms.UpdateMember(roomID, memberID, req)
	})
}

func (s *Server) handleRoomEnqueue(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req queueRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	trackIDs, ok := parseTrackIDs(w, req)
	if !ok {
		return
	}
	room, err := s.rooms.EnqueueMany(r.Context(), r.PathValue("roomId"), member.ID, trackIDs)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

// parseTrackIDs reads the tracks of an add: one, or a run of them. It answers
// the request itself when the ids are missing or malformed.
func parseTrackIDs(w http.ResponseWriter, req queueRequest) ([]uuid.UUID, bool) {
	raw := req.TrackIDs
	if req.TrackID != "" {
		raw = append([]string{req.TrackID}, raw...)
	}
	if len(raw) == 0 {
		writeError(w, http.StatusBadRequest, "a trackId or trackIds is required")
		return nil, false
	}
	if len(raw) > maxEnqueueBatch {
		writeError(w, http.StatusBadRequest, "too many tracks in one add")
		return nil, false
	}
	ids := make([]uuid.UUID, 0, len(raw))
	for _, value := range raw {
		id, err := uuid.Parse(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid trackId")
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

// handleRoomRemove drops one entry from a queue. A member edits their own; the
// host may edit anyone's.
func (s *Server) handleRoomRemove(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	room, err := s.rooms.Remove(r.PathValue("roomId"), member.ID, r.PathValue("itemId"))
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) handleRoomReorder(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req reorderRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	room, err := s.rooms.Reorder(r.PathValue("roomId"), member.ID, req.ItemIDs)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

// handleRoomClear empties the caller's queue. A host may empty anyone's by
// naming the owner with ?memberId=.
func (s *Server) handleRoomClear(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	room, err := s.rooms.Clear(r.PathValue("roomId"), member.ID, r.URL.Query().Get("memberId"))
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) handleRoomPause(w http.ResponseWriter, r *http.Request) {
	s.roomCommand(w, r, func(roomID, memberID string) (*rooms.Snapshot, error) {
		return s.rooms.Pause(roomID, memberID)
	})
}

func (s *Server) handleRoomResume(w http.ResponseWriter, r *http.Request) {
	s.roomCommand(w, r, func(roomID, memberID string) (*rooms.Snapshot, error) {
		return s.rooms.Resume(roomID, memberID)
	})
}

func (s *Server) handleRoomSkip(w http.ResponseWriter, r *http.Request) {
	s.roomCommand(w, r, func(roomID, memberID string) (*rooms.Snapshot, error) {
		return s.rooms.Skip(roomID, memberID)
	})
}

// handleRoomSeek moves the room position. Clients correct their drift with
// small seeks; under everyone-controls any member may ask.
func (s *Server) handleRoomSeek(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req seekRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	room, err := s.rooms.Seek(r.PathValue("roomId"), member.ID, req.PositionMs)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

// handleRoomSettings changes the room's rules: who may drive it, and whether
// saved ratings may skip a song. The host's alone.
func (s *Server) handleRoomSettings(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req rooms.Settings
	if !decodeJSON(w, r, &req) {
		return
	}
	room, err := s.rooms.UpdateSettings(r.PathValue("roomId"), member.ID, req)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

// handleRoomUnplayable hears that a member's client could not fetch the song
// that is on. The room moves on once that is true of everybody in it.
func (s *Server) handleRoomUnplayable(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req unplayableRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	room, err := s.rooms.Unplayable(r.PathValue("roomId"), member.ID, req.ItemID)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) handleRoomVote(w http.ResponseWriter, r *http.Request) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	var req voteRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var room *rooms.Snapshot
	var err error
	if req.AutoSkip == nil {
		room, err = s.rooms.Vote(r.Context(), r.PathValue("roomId"), member.ID, req.Score)
	} else {
		room, err = s.rooms.Vote(r.Context(), r.PathValue("roomId"), member.ID, req.Score, *req.AutoSkip)
	}
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

// handleClock reports the server clock; clients measure their offset from it
// and keep comparing their player to the room's anchored position.
func (s *Server) handleClock(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"nowMs": s.rooms.NowMs(),
		"listenTogether": map[string]any{
			"skipThreshold":        s.cfg.ListenTogether.SkipThreshold,
			"minVotersForSkip":     s.cfg.ListenTogether.MinVotersForSkip,
			"voterFractionForSkip": s.cfg.ListenTogether.VoterFractionForSkip,
		},
	})
}

// roomCommand wraps the commands that need only a member identity.
func (s *Server) roomCommand(w http.ResponseWriter, r *http.Request, fn func(roomID, memberID string) (*rooms.Snapshot, error)) {
	member, ok := s.callerMember(r, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "member identity required")
		return
	}
	room, err := fn(r.PathValue("roomId"), member.ID)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func writeRoomError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, rooms.ErrRoomNotFound), errors.Is(err, store.ErrNotFound),
		errors.Is(err, rooms.ErrNoSuchMember):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, rooms.ErrMemberNotFound), errors.Is(err, rooms.ErrForbidden),
		errors.Is(err, rooms.ErrWrongPassword):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, rooms.ErrNoPlayback):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, rooms.ErrInvalidVote), errors.Is(err, rooms.ErrInvalidOrder),
		errors.Is(err, rooms.ErrInvalidSeek), errors.Is(err, rooms.ErrInvalidControl),
		errors.Is(err, rooms.ErrInvalidMode), errors.Is(err, rooms.ErrInvalidPlace),
		errors.Is(err, rooms.ErrInvalidKeep), errors.Is(err, rooms.ErrKickSelf),
		errors.Is(err, rooms.ErrInvalidFade):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
