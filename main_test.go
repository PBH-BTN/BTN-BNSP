package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandshake(t *testing.T) {
	c := newCollector()
	c.policy.Enabled = true
	now := time.Now()
	if !c.accept("ip", now) || c.accept("ip", now.Add(599*time.Second)) || !c.accept("ip", now.Add(600*time.Second)) {
		t.Fatal("cooldown")
	}
	copy(peerID[:], "-BTBNSP-")
	a, b := net.Pipe()
	defer b.Close()
	b.SetDeadline(time.Now().Add(2 * time.Second))
	go c.handle(a, "ip")
	h := make([]byte, 68)
	copy(h, "\x13BitTorrent protocol")
	h[25] = 16
	b.Write(h)
	if _, err := io.ReadFull(b, h); err != nil || string(h[48:56]) != "-BTBNSP-" {
		t.Fatal("peer ID")
	}
	var n uint32
	binary.Read(b, binary.BigEndian, &n)
	msg := make([]byte, n)
	if _, err := io.ReadFull(b, msg); err != nil || !bytes.Contains(msg, []byte(client)) {
		t.Fatal("client")
	}
	body := []byte("\x14\x00d1:md11:ut_metadatai1e6:ut_pexi0eee")
	binary.Write(b, binary.BigEndian, uint32(len(body)))
	b.Write(body)
	if _, err := b.Read(h); err != io.EOF {
		t.Fatal("connection still open")
	}
	c.Lock()
	defer c.Unlock()
	if len(c.live) != 1 {
		t.Fatal("missing counts")
	}
	for _, m := range c.live {
		if len(m) != 1 || m["ut_metadata"] != 1 {
			t.Fatal(m)
		}
	}
}

func TestPull(t *testing.T) {
	c := newCollector()
	c.live[1] = map[string]int{"a": 2}
	handler := c.web("test")
	call := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/"+path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if call("snapshot", "bad").Code != 401 {
		t.Fatal("auth")
	}
	first := call("snapshot", "test")
	var data batch
	if json.Unmarshal(first.Body.Bytes(), &data) != nil || data.Counts["a"] != 2 {
		t.Fatal("snapshot")
	}
	c.live[1] = map[string]int{"a": 1}
	if json.Unmarshal(call("snapshot", "test").Body.Bytes(), &data) != nil || data.Counts["a"] != 1 {
		t.Fatal("concurrent samples")
	}
}

func TestRemotePolicy(t *testing.T) {
	c := newCollector()
	handler := c.web("test")
	apply := func(token, body string) int {
		r := httptest.NewRequest("POST", "/v1/snapshot", bytes.NewBufferString(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	now := time.Now()
	enable := `{"enabled":true,"seconds":20,"trackers":["udp://example.org:80"]}`
	if c.accept("a", now) || apply("bad", enable) != 401 || c.accept("b", now) {
		t.Fatal("collection before authenticated policy")
	}
	if apply("test", enable) != 204 || !c.accept("c", now) || c.policy.Seconds != 20 || len(c.policy.Trackers) != 1 {
		t.Fatal("policy not applied")
	}
	if apply("test", `{"enabled":false,"seconds":1}`) != 400 || !c.accept("d", now) {
		t.Fatal("invalid update replaced active policy")
	}
	done := make(chan struct{})
	go func() {
		c.waitForNextAnnounce(time.Now().Add(-10 * time.Second))
		close(done)
	}()
	if apply("test", `{"enabled":true,"seconds":5,"trackers":[]}`) != 204 {
		t.Fatal("interval update failed")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old interval retained")
	}
	if apply("test", `{"enabled":false,"seconds":60,"trackers":[]}`) != 204 || c.accept("e", now) || len(c.policy.Trackers) != 0 {
		t.Fatal("remote pause ignored")
	}
}
