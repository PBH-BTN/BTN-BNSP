package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
)

func TestCatalogRotation(t *testing.T) {
	c := newCollector()
	s := &catalog{path: filepath.Join(t.TempDir(), "torrents.sqlite")}
	c.catalog = s
	if err := s.open(); err != nil {
		t.Fatal(err)
	}
	defer func() { s.db.Close() }()
	s.record([20]byte{1}, "", 0)
	s.record([20]byte{1}, "sample", 987)
	s.record([20]byte{1}, "", 0)
	h := c.web("test")
	get := func(token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/v1/catalog", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(w, r)
		return w
	}
	if get("wrong").Code != 401 {
		t.Fatal("missing authentication")
	}
	w := get("test")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, err := os.Stat(s.path + ".pending"); !os.IsNotExist(err) {
		t.Fatal("old file remains")
	}
	if get("test").Code != 204 {
		t.Fatal("new catalog not empty")
	}
	path := filepath.Join(t.TempDir(), "copy.sqlite")
	if err := os.WriteFile(path, w.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	var size int
	if err = db.QueryRow("SELECT name,size FROM torrents").Scan(&name, &size); err != nil || name != "sample" || size != 987 {
		t.Fatal(err, name, size)
	}
	s.record([20]byte{2}, "next", 100)
	if get("test").Code != 200 {
		t.Fatal("next transfer")
	}
}

type brokenResponse struct{ *httptest.ResponseRecorder }

func (brokenResponse) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestCompressedCatalogRetry(t *testing.T) {
	c := newCollector()
	s := &catalog{path: filepath.Join(t.TempDir(), "torrents.sqlite")}
	c.catalog = s
	if err := s.open(); err != nil {
		t.Fatal(err)
	}
	defer func() { s.db.Close() }()
	s.record([20]byte{1}, "sample", 987)
	h := c.web("test")
	send := func(w http.ResponseWriter, encoding string) {
		r := httptest.NewRequest("POST", "/v1/catalog", nil)
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("Accept-Encoding", encoding)
		h.ServeHTTP(w, r)
	}
	send(brokenResponse{httptest.NewRecorder()}, "gzip")
	pending, err := os.ReadFile(s.path + ".pending")
	if err != nil {
		t.Fatal(err)
	}
	s.record([20]byte{2}, "next", 100)
	w := httptest.NewRecorder()
	send(w, "br, gzip")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Length") != "" {
		t.Fatal("expected streaming gzip")
	}
	gz, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	data, err := io.ReadAll(gz)
	if err != nil || !bytes.Equal(pending, data) {
		t.Fatal("invalid snapshot", err)
	}
	if _, err := os.Stat(s.path + ".pending"); !os.IsNotExist(err) {
		t.Fatal("snapshot retained")
	}
	w = httptest.NewRecorder()
	send(w, "gzip;q=0")
	if w.Code != 200 || !bytes.HasPrefix(w.Body.Bytes(), []byte("SQLite format 3")) {
		t.Fatal("raw fallback")
	}
}

func TestMetadata(t *testing.T) {
	raw := []byte("d6:lengthi123e4:name6:samplee")
	hash := sha1.Sum(raw)
	a, b := net.Pipe()
	defer a.Close()
	a.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		defer b.Close()
		h := make([]byte, 68)
		io.ReadFull(b, h)
		b.Write(h)
		readExtension(b, 0)
		sendExtension(b, 0, map[string]any{"metadata_size": len(raw), "m": map[string]int{"ut_metadata": 3}})
		readExtension(b, 3)
		header, _ := bencode.Marshal(map[string]int{"piece": 0, "msg_type": 1})
		msg := append(append([]byte{20, 1}, header...), raw...)
		binary.Write(b, binary.BigEndian, uint32(len(msg)))
		b.Write(msg)
	}()
	name, size := metadata(a, hash)
	if name != "sample" || size != 123 {
		t.Fatal(name, size)
	}
}
