package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A room created with options asks the server for exactly those: a bot
// opening a room for people each on their own device says so.
func TestCreateRoomWithSendsItsOptions(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/rooms" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"room":{"id":"r1","name":"car"},"memberId":"m1"}`))
	}))
	defer server.Close()

	room, err := New(server.URL).CreateRoomWith(context.Background(), RoomOptions{Name: "car", Controls: "everyone", Mode: ModeRemote})
	if err != nil {
		t.Fatal(err)
	}
	if room.RoomID != "r1" || room.MemberID != "m1" {
		t.Fatalf("room = %+v", room)
	}
	if got["name"] != "car" || got["controls"] != "everyone" || got["mode"] != "remote" {
		t.Fatalf("body = %v", got)
	}
	if _, sent := got["password"]; sent {
		t.Fatalf("an empty password was sent: %v", got)
	}
}
