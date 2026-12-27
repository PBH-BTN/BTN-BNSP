package main

import (
	"context"
	"crypto/rand"
	"log"
	random "math/rand/v2"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/dht/v2/krpc"
	"github.com/anacrolix/torrent/tracker"
)

type dynamicPool[T any] struct {
	mu       sync.Mutex
	queue    []T
	running  int
	maxQueue func() int
	maxWork  func() int
	fn       func(T)
}

func (p *dynamicPool[T]) enqueue(item T) {
	p.mu.Lock()
	limitQ := p.maxQueue()
	if limitQ <= 0 {
		limitQ = 1
	}
	if len(p.queue) >= limitQ {
		p.mu.Unlock()
		return
	}
	p.queue = append(p.queue, item)
	limitW := p.maxWork()
	if limitW <= 0 {
		limitW = 1
	}
	if p.running < limitW {
		p.running++
		go p.worker()
	}
	p.mu.Unlock()
}

func (p *dynamicPool[T]) worker() {
	for {
		p.mu.Lock()
		limitW := p.maxWork()
		if limitW <= 0 {
			limitW = 1
		}
		if len(p.queue) == 0 || p.running > limitW {
			p.running--
			p.mu.Unlock()
			return
		}
		item := p.queue[0]
		p.queue = p.queue[1:]
		p.mu.Unlock()
		p.fn(item)
	}
}

func (c *collector) currentPolicy() (policy, chan struct{}) {
	c.Lock()
	defer c.Unlock()
	return c.policy, c.policyChanged
}

func (c *collector) fetchMetadata(hash [20]byte, peer dht.Peer) bool {
	p, _ := c.currentPolicy()
	dialT := time.Duration(p.MetadataDialSeconds) * time.Second
	pieceT := time.Duration(p.MetadataPieceSeconds) * time.Second
	totalT := time.Duration(p.MetadataTotalSeconds) * time.Second
	c.metaActive.Add(1)
	defer c.metaActive.Add(-1)
	log.Printf("metadata start hash=%x peer=%s", hash, peer.String())
	if ok, reason := c.catalog.fetchWithTimeouts(hash, peer, dialT, pieceT, totalT); ok {
		c.metaOK.Add(1)
		log.Printf("metadata ok hash=%x peer=%s", hash, peer.String())
		return true
	} else {
		c.metaFail.Add(1)
		log.Printf("metadata failed hash=%x peer=%s reason=%s", hash, peer.String(), reason)
		return false
	}
}

func (c *collector) crawl(port int) {
	cfg := dht.NewDefaultServerConfig()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		log.Fatal(err)
	}
	cfg.Conn = conn

	type fetchJob struct {
		hash [20]byte
		peer dht.Peer
	}

	metaPool := &dynamicPool[fetchJob]{
		maxQueue: func() int { p, _ := c.currentPolicy(); return p.MetadataQueue },
		maxWork:  func() int { p, _ := c.currentPolicy(); return p.MetadataWorkers },
		fn:       func(job fetchJob) { c.fetchMetadata(job.hash, job.peer) },
	}
	observedPool := &dynamicPool[[20]byte]{
		maxQueue: func() int { p, _ := c.currentPolicy(); return p.ObservedQueue },
		maxWork:  func() int { return 1 },
		fn:       func(hash [20]byte) { c.catalog.record(hash, "", 0) },
	}

	// A bounded FIFO avoids repeatedly advertising the same popular torrent.
	var recentMu sync.Mutex
	recent := map[[20]byte]bool{}
	var history [8192][20]byte
	index := 0

	var server *dht.Server
	announcePool := &dynamicPool[[20]byte]{
		maxQueue: func() int { p, _ := c.currentPolicy(); return p.AnnounceQueue },
		maxWork:  func() int { p, _ := c.currentPolicy(); return p.AnnounceConcurrency },
		fn: func(hash [20]byte) {
			p, changed := c.currentPolicy()
			if !p.Enabled {
				return
			}
			recentMu.Lock()
			if recent[hash] {
				recentMu.Unlock()
				return
			}
			delete(recent, history[index])
			history[index] = hash
			recent[hash] = true
			index = (index + 1) % len(history)
			recentMu.Unlock()

			c.Lock()
			c.announces++
			c.Unlock()

			a, err := server.Announce(hash, port, false)
			if err == nil {
				dhtLimit := p.DhtPeers
				if dhtLimit <= 0 {
					dhtLimit = 16
				}
				dhtTimeout := time.Duration(p.DhtAnnounceSeconds) * time.Second
				if dhtTimeout <= 0 {
					dhtTimeout = 30 * time.Second
				}
				go func() {
					defer a.Close()
					timeout := time.After(dhtTimeout)
					remaining := dhtLimit
					for remaining > 0 {
						select {
						case result, ok := <-a.Peers:
							for _, peer := range result.Peers {
								if remaining == 0 {
									break
								}
								metaPool.enqueue(fetchJob{hash: hash, peer: peer})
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

			trackerLimit := p.TrackerPeers
			if trackerLimit <= 0 {
				trackerLimit = 16
			}
		trackers:
			for _, raw := range p.Trackers {
				select {
				case <-changed:
					break trackers
				default:
				}
				if strings.TrimSpace(raw) == "" {
					continue
				}
				trackerTimeout := time.Duration(p.TrackerTimeoutSeconds) * time.Second
				if trackerTimeout <= 0 {
					trackerTimeout = 8 * time.Second
				}
				ctx, cancel := context.WithTimeout(context.Background(), trackerTimeout)
				resp, err := (tracker.Announce{Context: ctx, TrackerUrl: strings.TrimSpace(raw), UserAgent: client, Request: tracker.AnnounceRequest{PeerId: peerID, InfoHash: hash, Port: uint16(port), Left: 1, Event: tracker.Started}}).Do()
				cancel()
				if err != nil {
					c.Lock()
					c.failures++
					c.Unlock()
				} else {
					for i, peer := range resp.Peers {
						if i >= trackerLimit {
							break
						}
						metaPool.enqueue(fetchJob{hash: hash, peer: dht.Peer{IP: peer.IP, Port: peer.Port}})
					}
				}
			}
			c.waitForNextAnnounce(time.Now())
		},
	}

	offer := func(hash [20]byte) {
		p, _ := c.currentPolicy()
		if !p.Enabled || hash == [20]byte{} {
			return
		}
		observedPool.enqueue(hash)
		announcePool.enqueue(hash)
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
					metaPool.enqueue(fetchJob{hash: q.A.InfoHash, peer: dht.Peer{IP: udpAddr.IP, Port: p}})
				}
			}
		}
		return true
	}
	server, err = dht.NewServer(cfg)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			p, _ := c.currentPolicy()
			if !p.Enabled {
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
	select {}
}

// Recalculate the remaining delay when Sparkle changes the interval.
func (c *collector) waitForNextAnnounce(last time.Time) {
	for {
		p, changed := c.currentPolicy()
		delay := time.Duration(p.Seconds)*time.Second - time.Since(last)
		if !p.Enabled || delay <= 0 {
			return
		}
		select {
		case <-changed:
		case <-time.After(delay):
			return
		}
	}
}
