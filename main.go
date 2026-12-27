package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/bencode"
)

const client = "BTN-BNSP/1.0 (github.com/PBH-BTN/BTN-BNSP)"

var peerID [20]byte
var validName = regexp.MustCompile(`^[a-zA-Z0-9_.+-]{1,64}$`)

type batch struct {
	ID     string         `json:"id"`
	Hour   int64          `json:"hour"`
	Counts map[string]int `json:"counts"`
}

type policy struct {
	Enabled  bool     `json:"enabled"`
	Trackers []string `json:"trackers"`
	Seconds  int      `json:"seconds"`
}

type collector struct {
	policy        policy
	policyChanged chan struct{}
	sync.Mutex
	blocked                         map[string]time.Time
	live                            map[int64]map[string]int
	catalog                         *catalog
	handshakes, announces, failures int
	metaActive, metaOK, metaFail    atomic.Int64
}

func newCollector() *collector {
	return &collector{policyChanged: make(chan struct{}), blocked: make(map[string]time.Time), live: make(map[int64]map[string]int)}
}

func (c *collector) accept(ip string, now time.Time) bool {
	c.Lock()
	defer c.Unlock()
	if !c.policy.Enabled || now.Before(c.blocked[ip]) || len(c.blocked) >= 100000 {
		return false
	}
	c.blocked[ip] = now.Add(600 * time.Second)
	return true
}

func (c *collector) handle(conn net.Conn, ip string) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	var h [68]byte
	if _, err := io.ReadFull(conn, h[:]); err != nil || string(h[:20]) != "\x13BitTorrent protocol" {
		return
	}
	extended := h[25]&16 != 0
	clear(h[20:28])
	h[25] = 16
	copy(h[48:], peerID[:])
	if _, err := conn.Write(h[:]); err != nil {
		return
	}
	defer func() {
		c.Lock()
		c.handshakes++
		c.blocked[ip] = time.Now().Add(600 * time.Second)
		c.Unlock()
	}()
	if !extended {
		return
	}
	if sendExtension(conn, 0, map[string]any{"m": map[string]int{}, "v": client}) != nil {
		return
	}
	for budget := 65536; budget >= 4; {
		var n uint32
		if binary.Read(conn, binary.BigEndian, &n) != nil || n > uint32(budget-4) {
			return
		}
		budget -= 4 + int(n)
		buf := make([]byte, n)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		if n < 2 || buf[0] != 20 || buf[1] != 0 {
			continue
		}
		var ext struct {
			M map[string]int `bencode:"m"`
		}
		if bencode.Unmarshal(buf[2:], &ext) != nil {
			return
		}
		c.Lock()
		defer c.Unlock()
		hour := time.Now().Unix() / 3600
		counts := c.live[hour]
		if counts == nil {
			counts = make(map[string]int)
			c.live[hour] = counts
		}
		for name, id := range ext.M {
			if id > 0 && id <= 255 && validName.MatchString(name) && (len(counts) < 512 || counts[name] > 0) {
				counts[name]++
			}
		}
		return
	}
}

var page = template.Must(template.New("status").Parse(`<!doctype html><meta charset=utf-8><meta http-equiv=refresh content=15><title>BTN-BNSP</title>
<style>body{font:16px system-ui;max-width:44rem;margin:5vh auto;padding:1rem;background:#111827;color:#eef}h1,b{color:#5eead4}td{padding:.4rem 2rem .4rem 0}</style>
<h1>BTN-BNSP</h1>
<p>{{if not .Seconds}}Waiting for Sparkle policy{{else if .Enabled}}Collecting · {{.Seconds}}s interval · {{.Trackers}} trackers{{else}}Paused by Sparkle{{end}}</p>
Announce attempts <b>{{.Attempts}}</b> · Tracker errors <b>{{.Errors}}</b> · Handshakes <b>{{.Total}}</b> · Cooling down <b>{{.Blocked}}</b><br>
Metadata fetching <b>{{.MetaActive}}</b> · Succeeded <b>{{.MetaOK}}</b> · Failed <b>{{.MetaFail}}</b>
<h2>Pending observations</h2><table>{{range $key,$value:=.Counts}}<tr><td>{{$key}}</td><td>{{$value}}</td></tr>{{else}}No observations yet{{end}}</table>`))

func (c *collector) web(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		c.Lock()
		totals := map[string]int{}
		for _, m := range c.live {
			for k, v := range m {
				totals[k] += v
			}
		}
		data := map[string]any{
			"Enabled": c.policy.Enabled, "Seconds": c.policy.Seconds, "Trackers": len(c.policy.Trackers),
			"Counts": totals, "Attempts": c.announces, "Errors": c.failures, "Total": c.handshakes, "Blocked": len(c.blocked),
			"MetaActive": c.metaActive.Load(), "MetaOK": c.metaOK.Load(), "MetaFail": c.metaFail.Load(),
		}
		c.Unlock()
		page.Execute(w, data)
	})
	mux.HandleFunc("POST /v1/{action}", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(401)
			return
		}
		if r.PathValue("action") == "catalog" && c.catalog != nil {
			c.catalog.download(w, r)
			return
		}
		var config *policy
		if r.PathValue("action") == "snapshot" && r.ContentLength != 0 {
			config = new(policy)
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
			if decoder.Decode(config) != nil || decoder.Decode(new(policy)) != io.EOF ||
				config.Seconds < 5 || config.Seconds > 3600 {
				w.WriteHeader(400)
				return
			}
		}
		c.Lock()
		if config != nil && (config.Enabled != c.policy.Enabled || config.Seconds != c.policy.Seconds ||
			!slices.Equal(config.Trackers, c.policy.Trackers)) {
			close(c.policyChanged)
			c.policyChanged = make(chan struct{})
			c.policy = *config
		}
		if r.PathValue("action") != "snapshot" {
			c.Unlock()
			w.WriteHeader(404)
			return
		}
		var oldest int64
		for hour := range c.live {
			if oldest == 0 || hour < oldest {
				oldest = hour
			}
		}
		counts := c.live[oldest]
		delete(c.live, oldest)
		c.Unlock()
		if counts == nil {
			w.WriteHeader(204)
			return
		}
		var id [16]byte
		rand.Read(id[:])
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(batch{hex.EncodeToString(id[:]), oldest, counts})
	})
	return mux
}

func main() {
	cfg, err := loadConfig(flag.CommandLine, os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	copy(peerID[:], "-BTBNSP-")
	rand.Read(peerID[8:])
	c := newCollector()
	c.catalog = &catalog{path: cfg.DB}
	if err := c.catalog.open(); err != nil {
		log.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{Port: cfg.Port})
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		srv := http.Server{Addr: cfg.Web, Handler: c.web(cfg.Token), ReadTimeout: 5 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 30 * time.Second}
		log.Fatal(srv.ListenAndServe())
	}()
	go c.crawl(cfg.Port)
	go func() {
		for now := range time.Tick(time.Minute) {
			c.Lock()
			for ip, until := range c.blocked {
				if !now.Before(until) {
					delete(c.blocked, ip)
				}
			}
			for hour := range c.live {
				if hour < now.Unix()/3600-720 {
					delete(c.live, hour)
				}
			}
			c.Unlock()
		}
	}()
	slots := make(chan struct{}, 256)
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			log.Fatal(err)
		}
		ip := conn.RemoteAddr().(*net.TCPAddr).IP.String()
		if !c.accept(ip, time.Now()) {
			conn.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); c.handle(conn, ip) }()
		default:
			conn.Close()
		}
	}
}
