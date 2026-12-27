package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func sendExtension(conn net.Conn, id byte, value any) error {
	payload, err := bencode.Marshal(value)
	if err != nil {
		return err
	}
	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(payload)+2))
	_, err = conn.Write(append(append(prefix, 20, id), payload...))
	return err
}

func readExtension(conn net.Conn, id byte) []byte {
	for i := 0; i < 512; i++ {
		var n uint32
		if binary.Read(conn, binary.BigEndian, &n) != nil || n > 4<<20 {
			return nil
		}
		if n == 0 {
			continue
		}
		if n < 2 {
			if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
				return nil
			}
			continue
		}
		var head [2]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return nil
		}
		if head[0] != 20 || head[1] != id {
			if _, err := io.CopyN(io.Discard, conn, int64(n-2)); err != nil {
				return nil
			}
			continue
		}
		if n > 65536 {
			return nil
		}
		buf := make([]byte, n-2)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return nil
		}
		return buf
	}
	return nil
}

// BEP 9 runs separately from inbound observations. Never request file content.
func (s *catalog) fetch(hash [20]byte, peer dht.Peer) bool {
	ip := peer.IP
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || peer.Port <= 0 || peer.Port > 65535 {
		return false
	}
	conn, err := net.DialTimeout("tcp", peer.String(), 5*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	name, size := metadata(conn, hash)
	if name == "" {
		return false
	}
	s.record(hash, name, size)
	return true
}

func metadata(conn net.Conn, hash [20]byte) (string, int64) {
	var h [68]byte
	copy(h[:], "\x13BitTorrent protocol")
	h[25] = 16
	copy(h[28:48], hash[:])
	copy(h[48:], peerID[:])
	if _, err := conn.Write(h[:]); err != nil {
		return "", 0
	}
	if _, err := io.ReadFull(conn, h[:]); err != nil || string(h[:20]) != "\x13BitTorrent protocol" || h[25]&16 == 0 || !bytes.Equal(h[28:48], hash[:]) {
		return "", 0
	}
	if sendExtension(conn, 0, map[string]any{"m": map[string]int{"ut_metadata": 1}, "v": client}) != nil {
		return "", 0
	}
	var ext struct {
		M    map[string]int `bencode:"m"`
		Size int            `bencode:"metadata_size"`
	}
	if bencode.Unmarshal(readExtension(conn, 0), &ext) != nil || ext.Size <= 0 || ext.Size > 4<<20 {
		return "", 0
	}
	id := ext.M["ut_metadata"]
	if id < 1 || id > 255 {
		return "", 0
	}
	raw := make([]byte, 0, ext.Size)
	for piece := 0; len(raw) < ext.Size; piece++ {
		if sendExtension(conn, byte(id), map[string]int{"msg_type": 0, "piece": piece}) != nil {
			return "", 0
		}
		buf := bytes.NewBuffer(readExtension(conn, 1))
		var header struct {
			Type  int `bencode:"msg_type"`
			Piece int `bencode:"piece"`
		}
		if bencode.NewDecoder(buf).Decode(&header) != nil || header.Type != 1 || header.Piece != piece || buf.Len() != min(16384, ext.Size-len(raw)) {
			return "", 0
		}
		raw = append(raw, buf.Bytes()...)
	}
	if sha1.Sum(raw) != hash {
		return "", 0
	}
	var info metainfo.Info
	if bencode.Unmarshal(raw, &info) != nil || (info.Private != nil && *info.Private) {
		return "", 0
	}
	name := strings.TrimSpace(info.BestName())
	size := info.TotalLength()
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) || len(name) > 1024 || size <= 0 {
		return "", 0
	}
	return name, size
}
