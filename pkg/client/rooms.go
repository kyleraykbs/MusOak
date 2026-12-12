package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// RoomMember is one participant in a room. UserID is empty for guests.
type RoomMember struct {
	ID          string `json:"id"`
	UserID      string `json:"userId,omitempty"`
	Name        string `json:"name"`
	JoinedAtMs  int64  `json:"joinedAtMs"`
	IconURL     string `json:"iconUrl,omitempty"`
	IconVersion int    `json:"iconVersion,omitempty"`
	// Away is a member whose connection dropped while they had songs queued:
	// still in the room, songs and all, but not here.
	Away bool `json:"away,omitempty"`
	// Place is "here" (with the room's speaker, own device muted) or "remote";
	// empty in a hybrid room until the member has said.
	Place string `json:"place,omitempty"`
	// Keep is what becomes of their queued songs when they go: "always",
	// "leave" or "brief".
	Keep string `json:"keep,omitempty"`
}

// QueueItem is one entry of a room's queue.
type QueueItem struct {
	ID         string   `json:"id"`
	TrackID    string   `json:"trackId"`
	Title      string   `json:"title"`
	AddedBy    string   `json:"addedBy"`
	AddedAtMs  int64    `json:"addedAtMs"`
	DurationMs int64    `json:"durationMs,omitempty"`
	ArtworkURL string   `json:"artworkUrl,omitempty"`
	ArtistIDs  []string `json:"artistIds,omitempty"`
	// Artists is the names in credit order, the same "artists" a track
	// response carries: the row shows them under the title.
	Artists []string `json:"artists,omitempty"`
}

// RoomPlayback is the room's current song and where the server says it is.
// PositionMs is at AtMs on the server clock, so a client can extrapolate
// between the once-a-second updates.
type RoomPlayback struct {
	Item       QueueItem          `json:"item"`
	PositionMs int64              `json:"positionMs"`
	AtMs       int64              `json:"atMs"`
	Started    bool               `json:"started"`
	Paused     bool               `json:"paused"`
	DurationMs int64              `json:"durationMs"`
	Votes      map[string]float64 `json:"votes"`
	MeanScore  float64            `json:"meanScore"`
}

// PositionAt is where the room should be at serverNowMs.
func (p *RoomPlayback) PositionAt(serverNowMs int64) int64 {
	if p == nil {
		return 0
	}
	if !p.Started || p.Paused {
		return p.PositionMs
	}
	position := p.PositionMs + serverNowMs - p.AtMs
	if position < 0 {
		return 0
	}
	return position
}

// RoomSkipRules are the tunables shown next to the vote buttons.
type RoomSkipRules struct {
	SkipThreshold        float64 `json:"skipThreshold"`
	MinVotersForSkip     int     `json:"minVotersForSkip"`
	VoterFractionForSkip float64 `json:"voterFractionForSkip"`
}

type Room struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Controls string `json:"controls"`
	AutoSkip bool   `json:"autoSkip"`
	// Mode is "speaker", "remote" or "hybrid".
	Mode        string                 `json:"mode,omitempty"`
	CreatedAtMs int64                  `json:"createdAtMs"`
	Members     []RoomMember           `json:"members"`
	MemberCount int                    `json:"memberCount"`
	Queues      map[string][]QueueItem `json:"queues"`
	MasterQueue []QueueItem            `json:"masterQueue"`
	Current     *RoomPlayback          `json:"current,omitempty"`
	ServerNowMs int64                  `json:"serverNowMs"`
	Seq         int64                  `json:"seq"`
	Skip        RoomSkipRules          `json:"skip"`
}

// Pending is the play order with the current song taken out: what the room
// will play after this one.
func (r *Room) Pending() []QueueItem {
	current := ""
	if r.Current != nil {
		current = r.Current.Item.ID
	}
	pending := make([]QueueItem, 0, len(r.MasterQueue))
	for _, item := range r.MasterQueue {
		if item.ID != current {
			pending = append(pending, item)
		}
	}
	return pending
}

// RoomMemberID reports which member id this client joined as.
func (r *Room) HasMember(memberID string) bool {
	for _, member := range r.Members {
		if member.ID == memberID {
			return true
		}
	}
	return false
}

// RoomClient is a room seen through this client's membership.
type RoomClient struct {
	client   *Client
	RoomID   string
	MemberID string
}

// Client exposes the underlying client (for auth state and media helpers).
func (r *RoomClient) Client() *Client { return r.client }

type roomEnvelope struct {
	Room     *Room  `json:"room"`
	MemberID string `json:"memberId"`
}

// CreateRoom opens a room; the caller becomes its host.
func (c *Client) CreateRoom(ctx context.Context, name, controls string) (*RoomClient, error) {
	body := map[string]string{"name": name}
	if controls != "" {
		body["controls"] = controls
	}
	var out roomEnvelope
	if err := c.do(ctx, http.MethodPost, "/api/v1/rooms", body, &out); err != nil {
		return nil, err
	}
	if out.MemberID != "" {
		c.SetMemberID(out.MemberID)
	}
	return &RoomClient{client: c, RoomID: out.Room.ID, MemberID: out.MemberID}, nil
}

// RoomOptions are what a room is created with; empty fields take the server's
// defaults (everyone drives, hybrid, no password).
type RoomOptions struct {
	Name     string `json:"name,omitempty"`
	Controls string `json:"controls,omitempty"`
	// Mode is "speaker", "remote" or "hybrid".
	Mode     string `json:"mode,omitempty"`
	Password string `json:"password,omitempty"`
}

// Room modes.
const (
	ModeSpeaker = "speaker"
	ModeRemote  = "remote"
	ModeHybrid  = "hybrid"
)

// CreateRoomWith opens a room with the given options; the caller becomes its
// host.
func (c *Client) CreateRoomWith(ctx context.Context, options RoomOptions) (*RoomClient, error) {
	var out roomEnvelope
	if err := c.do(ctx, http.MethodPost, "/api/v1/rooms", options, &out); err != nil {
		return nil, err
	}
	if out.MemberID != "" {
		c.SetMemberID(out.MemberID)
	}
	return &RoomClient{client: c, RoomID: out.Room.ID, MemberID: out.MemberID}, nil
}

// JoinRoom joins a room, generating a guest identity when needed.
func (c *Client) JoinRoom(ctx context.Context, roomID string) (*RoomClient, error) {
	var out roomEnvelope
	if err := c.do(ctx, http.MethodPost, "/api/v1/rooms/"+roomID+"/join", nil, &out); err != nil {
		return nil, err
	}
	if out.MemberID != "" {
		c.SetMemberID(out.MemberID)
	}
	return &RoomClient{client: c, RoomID: out.Room.ID, MemberID: out.MemberID}, nil
}

// Rooms lists every room.
func (c *Client) Rooms(ctx context.Context) ([]Room, error) {
	var out struct {
		Rooms []Room `json:"rooms"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/rooms", nil, &out); err != nil {
		return nil, err
	}
	return out.Rooms, nil
}

// Snapshot fetches the room state.
func (r *RoomClient) Snapshot(ctx context.Context) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodGet, "/api/v1/rooms/"+r.RoomID, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Queue appends a track.
func (r *RoomClient) Queue(ctx context.Context, trackID string) (*Room, error) {
	return r.QueueMany(ctx, []string{trackID})
}

// MaxQueueBatch is how many tracks one add may carry. The server holds the room
// lock across a batch, so it refuses more; QueueMany splits longer runs.
const MaxQueueBatch = 500

// QueueMany appends a run of tracks as one edit: a playlist added to a room is
// one change, not one per song. Each song on its own is a round trip that
// answers with the whole room, so a run of them is a run of whole rooms.
func (r *RoomClient) QueueMany(ctx context.Context, trackIDs []string) (*Room, error) {
	if len(trackIDs) == 0 {
		return nil, errors.New("musoak: no tracks to queue")
	}
	var room *Room
	for start := 0; start < len(trackIDs); start += MaxQueueBatch {
		var out Room
		body := map[string][]string{"trackIds": trackIDs[start:min(start+MaxQueueBatch, len(trackIDs))]}
		if err := r.client.do(ctx, http.MethodPost, r.path("/queue"), body, &out); err != nil {
			return nil, err
		}
		room = &out
	}
	return room, nil
}

// Remove drops a queued item.
func (r *RoomClient) Remove(ctx context.Context, itemID string) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodDelete, r.path("/queue/"+itemID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Reorder rearranges the queue.
func (r *RoomClient) Reorder(ctx context.Context, itemIDs []string) (*Room, error) {
	var out Room
	body := map[string][]string{"itemIds": itemIDs}
	if err := r.client.do(ctx, http.MethodPost, r.path("/queue/reorder"), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Pause freezes the room.
func (r *RoomClient) Pause(ctx context.Context) (*Room, error) {
	return r.command(ctx, "/pause")
}

// Resume continues a paused room.
func (r *RoomClient) Resume(ctx context.Context) (*Room, error) {
	return r.command(ctx, "/resume")
}

// Skip advances past the current track.
func (r *RoomClient) Skip(ctx context.Context) (*Room, error) {
	return r.command(ctx, "/skip")
}

// RoomSettings are the rules a host may change; a nil field is left alone.
type RoomSettings struct {
	Controls *string `json:"controls,omitempty"`
	AutoSkip *bool   `json:"autoSkip,omitempty"`
	// Mode is "speaker", "remote" or "hybrid".
	Mode *string `json:"mode,omitempty"`
}

// UpdateSettings changes who may drive the room and whether saved ratings may
// skip a song. Only the host may.
func (r *RoomClient) UpdateSettings(ctx context.Context, settings RoomSettings) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodPost, r.path("/settings"), settings, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Unplayable reports that this member could not fetch the song that is on; the
// room moves on once every member has said so.
func (r *RoomClient) Unplayable(ctx context.Context, itemID string) (*Room, error) {
	var out Room
	body := map[string]string{"itemId": itemID}
	if err := r.client.do(ctx, http.MethodPost, r.path("/unplayable"), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Seek moves the room position; clients correct their drift with small seeks.
func (r *RoomClient) Seek(ctx context.Context, positionMs int64) (*Room, error) {
	var out Room
	body := map[string]int64{"positionMs": positionMs}
	if err := r.client.do(ctx, http.MethodPost, r.path("/seek"), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Vote scores the current track from 0.1 (bad) to 5.0 (great).
func (r *RoomClient) Vote(ctx context.Context, score float64, autoSkip ...bool) (*Room, error) {
	var out Room
	body := struct {
		Score    float64 `json:"score"`
		AutoSkip bool    `json:"autoSkip,omitempty"`
	}{Score: score}
	if len(autoSkip) > 0 {
		body.AutoSkip = autoSkip[0]
	}
	if err := r.client.do(ctx, http.MethodPost, r.path("/vote"), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Kick takes a member out of the room, and their queue with them. Only the
// host may, and anybody but themselves.
func (r *RoomClient) Kick(ctx context.Context, memberID string) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodDelete, r.path("/members/"+url.PathEscape(memberID)), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MemberSettings are what a member says about themselves in a room; a nil
// field is left alone.
type MemberSettings struct {
	Place *string `json:"place,omitempty"`
	Keep  *string `json:"keep,omitempty"`
}

// UpdateMember says where this member is listening from and what becomes of
// their queued songs when they go.
func (r *RoomClient) UpdateMember(ctx context.Context, settings MemberSettings) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodPost, r.path("/me"), settings, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// End ends the room for everybody in it. Only its host may.
func (r *RoomClient) End(ctx context.Context) error {
	return r.client.do(ctx, http.MethodPost, r.path("/end"), nil, nil)
}

// Leave removes this member from the room.
func (r *RoomClient) Leave(ctx context.Context) error {
	return r.client.do(ctx, http.MethodPost, r.path("/leave"), nil, nil)
}

func (r *RoomClient) command(ctx context.Context, suffix string) (*Room, error) {
	var out Room
	if err := r.client.do(ctx, http.MethodPost, r.path(suffix), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (r *RoomClient) path(suffix string) string {
	return "/api/v1/rooms/" + r.RoomID + suffix
}

// Events subscribes to room events; pass an empty roomID for every room.
// The channel closes when ctx ends or the connection drops.
func (c *Client) Events(ctx context.Context, roomID string) (<-chan Event, error) {
	path := "/api/v1/ws"
	if roomID != "" {
		path += "?roomId=" + roomID
	}
	return c.streamEvents(ctx, path)
}

// Events subscribes to this room's event stream.
func (r *RoomClient) Events(ctx context.Context) (<-chan Event, error) {
	return r.client.Events(ctx, r.RoomID)
}

// Event is one message from the room event stream. Seq is per-room: a gap in it
// means events were missed, and the snapshot is the way back.
type Event struct {
	Type   string          `json:"type"`
	RoomID string          `json:"roomId,omitempty"`
	Seq    int64           `json:"seq,omitempty"`
	AtMs   int64           `json:"atMs,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// Event types.
const (
	EventMemberJoined = "member_joined"
	EventMemberLeft   = "member_left"
	EventHostChanged  = "host_changed"
	EventQueueUpdated = "queue_updated"
	EventPlayback     = "playback"
	EventRoomClosed   = "room_closed"
	EventRoomUpdated  = "room_updated"
	// EventMemberUpdated is a member who went away or came back.
	EventMemberUpdated = "member_updated"
)

// DecodeData decodes the event payload into v.
func (e Event) DecodeData(v any) error {
	if len(e.Data) == 0 {
		return nil
	}
	return json.Unmarshal(e.Data, v)
}

// PlaybackEvent is the payload of playback: the whole current state, or a null
// current when the room has nothing playing.
type PlaybackEvent struct {
	Current *RoomPlayback `json:"current"`
}

// QueueEvent is the payload of queue_updated: one member's queue, or notice
// that they left and their queue is gone.
type QueueEvent struct {
	MemberID    string      `json:"memberId"`
	MemberQueue []QueueItem `json:"memberQueue"`
	Gone        bool        `json:"gone"`
	// Master is the room's play order after the change. The server is its only
	// author, so a follower can take it as it comes; nil means an older server
	// that leaves the order to be derived or refetched.
	Master []QueueItem `json:"master,omitempty"`
}

// HostChangedEvent is the payload of host_changed.
type HostChangedEvent struct {
	Host string `json:"host"`
	Was  string `json:"was"`
}
