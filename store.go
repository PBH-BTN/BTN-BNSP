package main

import (
	"compress/gzip"
	"database/sql"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// A single compact, rollback-journal database can be closed and streamed as-is.
type catalog struct {
	mu      sync.Mutex
	sending sync.Mutex
	path    string
	db      *sql.DB
	full    bool
}

func (s *catalog) open() error {
	db, err := sql.Open("sqlite", s.path)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	// Keep each snapshot below the collector's 256 MiB transport limit.
	_, err = db.Exec("PRAGMA page_size=4096; PRAGMA max_page_count=61440; CREATE TABLE IF NOT EXISTS torrents(info_hash TEXT PRIMARY KEY, name TEXT, size INTEGER) WITHOUT ROWID")
	if err != nil {
		db.Close()
		return err
	}
	s.db = db
	s.full = false
	return nil
}

func (s *catalog) record(hash [20]byte, name string, size int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		if err := s.open(); err != nil {
			log.Print("catalog unavailable")
			return
		}
	}
	if s.full {
		return
	}
	_, err := s.db.Exec(`INSERT INTO torrents VALUES(?,NULLIF(?,''),NULLIF(?,0))
 ON CONFLICT(info_hash) DO UPDATE SET name=excluded.name,size=excluded.size WHERE excluded.name IS NOT NULL`, hex.EncodeToString(hash[:]), name, size)
	if err != nil {
		if strings.Contains(err.Error(), "database or disk is full") {
			s.full = true
		}
		log.Print("catalog write failed")
	}
}

func (s *catalog) rotate(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return os.ErrNotExist
	}
	var exists bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM torrents)").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return os.ErrNotExist
	}
	err := s.db.Close()
	s.db = nil
	if err != nil {
		return err
	}
	if err = os.Rename(s.path, path); err != nil {
		return err
	}
	return s.open()
}

func (s *catalog) download(w http.ResponseWriter, r *http.Request) {
	if !s.sending.TryLock() {
		w.WriteHeader(409)
		return
	}
	defer s.sending.Unlock()
	path := s.path + ".pending"
	// An interrupted transfer or restart leaves one closed file for the next poll.
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err = s.rotate(path); err != nil {
			if os.IsNotExist(err) {
				w.WriteHeader(204)
			} else {
				w.WriteHeader(500)
			}
			return
		}
	}
	file, err := os.Open(path)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Add("Vary", "Accept-Encoding")
	var dst io.Writer = w
	var compressed *gzip.Writer
	for encoding := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			compressed = gzip.NewWriter(w)
			dst = compressed
			break
		}
	}
	if compressed == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	n, err := io.Copy(dst, file)
	file.Close()
	if err != nil || n != info.Size() {
		return
	}
	// The final compressed block and checksum must reach the response before cleanup.
	if compressed != nil && compressed.Close() != nil {
		return
	}
	if http.NewResponseController(w).Flush() == nil {
		if os.Remove(path) != nil {
			log.Print("catalog cleanup failed")
		}
	}
}
