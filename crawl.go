package main

import (
	"context"
	"crypto/rand"
	"log"
	random "math/rand/v2"
	"net"
	"strings"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/dht/v2/krpc"
	"github.com/anacrolix/torrent/tracker"
)

func (c *collector) fetchMetadata(hash [20]byte, peer dht.Peer) bool {
	c.metaActive.Add(1)
	defer c.metaActive.Add(-1)
	log.Printf("metadata start hash=%x peer=%s", hash, peer.String())
	if c.catalog.fetch(hash, peer) {
		c.metaOK.Add(1)
		log.Printf("metadata ok hash=%x peer=%s", hash, peer.String())
		return true
	}
	c.metaFail.Add(1)
	log.Printf("metadata failed hash=%x peer=%s", hash, peer.String())
	return false
}

func (c *collector) crawl(port int) {
	cfg := dht.NewDefaultServerConfig()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		log.Fatal(err)
	}
	cfg.Conn = conn
	queue := make(chan [20]byte, 256)
	observed := make(chan [20]byte, 4096)
	type fetchJob struct {
		hash [20]byte
		peer dht.Peer
	}
	fetchJobs := make(chan fetchJob, 4096)
	for i := 0; i < 1024; i++ {
		go func() {
			for job := range fetchJobs {
				c.fetchMetadata(job.hash, job.peer)
			}
		}()
	}
	go func() {
		for hash := range observed {
			c.catalog.record(hash, "", 0)
		}
	}()
	offer := func(hash [20]byte) {
		c.Lock()
		enabled := c.policy.Enabled
		c.Unlock()
		if !enabled || hash == [20]byte{} {
			return
		}
		select {
		case observed <- hash:
		default:
		}
		select {
		case queue <- hash:
		default:
		}
	}
	cfg.OnQuery = func(q *krpc.Msg, addr net.Addr) bool {
		if q.A != nil && (q.Q == "get_peers" || q.Q == "announce_peer") {
			offer(q.A.InfoHash)
			if q.Q == "announce_peer" {
				if udpAddr, ok := addr.(*net.UDPAddr); ok && udpAddr.IP != nil {
					p := udpAddr.Port
					if !q.A.ImpliedPort && q.A.Port != nil && *q.A.Port > 0 {
						p = *q.A.Port
					}
					select {
					case fetchJobs <- fetchJob{hash: q.A.InfoHash, peer: dht.Peer{IP: udpAddr.IP, Port: p}}:
					default:
					}
				}
			}
		}
		return true
	}
	server, err := dht.NewServer(cfg)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			c.Lock()
			active := c.policy.Enabled
			c.Unlock()
			if !active {
				time.Sleep(10 * time.Second)
				continue
			}
			nodes := server.Nodes()
			if len(nodes) == 0 {
				server.Bootstrap()
			} else {
				node := nodes[random.IntN(len(nodes))]
				var target krpc.ID
				rand.Read(target[:])
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				reply := server.Query(ctx, dht.NewAddr(node.Addr.UDP()), "sample_infohashes", dht.QueryInput{MsgArgs: krpc.MsgArgs{Target: target}, NumTries: 1}).Reply.R
				cancel()
				if reply != nil && reply.Samples != nil {
					for _, hash := range *reply.Samples {
						offer(hash)
					}
				}
			}
			time.Sleep(30 * time.Second)
		}
	}()
	// A bounded FIFO avoids repeatedly advertising the same popular torrent.
	recent := map[[20]byte]bool{}
	var history [8192][20]byte
	index := 0
	for hash := range queue {
		c.Lock()
		cfg, changed := c.policy, c.policyChanged
		c.Unlock()
		if !cfg.Enabled || recent[hash] {
			continue
		}
		delete(recent, history[index])
		history[index] = hash
		recent[hash] = true
		index = (index + 1) % len(history)
		c.Lock()
		c.announces++
		c.Unlock()
		a, err := server.Announce(hash, port, false)
		if err == nil {
			go func() {
				defer a.Close()
				timeout := time.After(30 * time.Second)
				candidates := make(chan dht.Peer, 16)
				defer close(candidates)
				go func() {
					for peer := range candidates {
						if c.fetchMetadata(hash, peer) {
							return
						}
					}
				}()
				remaining := 16
				for remaining > 0 {
					select {
					case result, ok := <-a.Peers:
						for _, peer := range result.Peers {
							if remaining == 0 {
								break
							}
							candidates <- peer
							remaining--
						}
						if !ok {
							return
						}
					case <-timeout:
						return
					}
				}
			}()
		}
	trackers:
		for _, raw := range cfg.Trackers {
			select {
			case <-changed:
				break trackers
			default:
			}
			if strings.TrimSpace(raw) == "" {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			resp, err := (tracker.Announce{Context: ctx, TrackerUrl: strings.TrimSpace(raw), UserAgent: client, Request: tracker.AnnounceRequest{PeerId: peerID, InfoHash: hash, Port: uint16(port), Left: 1, Event: tracker.Started}}).Do()
			cancel()
			if err != nil {
				c.Lock()
				c.failures++
				c.Unlock()
			} else {
				for i, peer := range resp.Peers {
					if i >= 16 {
						break
					}
					select {
					case fetchJobs <- fetchJob{hash: hash, peer: dht.Peer{IP: peer.IP, Port: peer.Port}}:
					default:
					}
				}
			}
		}
		c.waitForNextAnnounce(time.Now())
	}
}

// Recalculate the remaining delay when Sparkle changes the interval.
func (c *collector) waitForNextAnnounce(last time.Time) {
	for {
		c.Lock()
		cfg, changed := c.policy, c.policyChanged
		c.Unlock()
		delay := time.Duration(cfg.Seconds)*time.Second - time.Since(last)
		if !cfg.Enabled || delay <= 0 {
			return
		}
		select {
		case <-changed:
		case <-time.After(delay):
			return
		}
	}
}
