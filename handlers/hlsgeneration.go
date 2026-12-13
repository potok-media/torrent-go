package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/potok-media/potok-torrentgo/media"
	"github.com/potok-media/potok-torrentgo/storage"
)

const (
	hlsGenerationTTL        = 2 * time.Minute
	hlsGenerationCacheSize  = 4
	hlsMaxSequentialCatchup = 2
)

var errHLSGenerationExpired = errors.New("hls generation expired")

// hlsGenerationManager owns per-player immutable generations. A generation may replace its
// sequential cursor epoch after a seek, but its output contract, init and segment URLs never change.
type hlsGenerationManager struct {
	mu       sync.Mutex
	sessions map[string]*hlsGeneration
}

type hlsGeneration struct {
	id         string
	sid        string
	hash       string
	file       string
	lastAccess time.Time
	renditions map[string]*hlsContinuousRendition
	cleanupMu  sync.Mutex
	cleanups   map[string]func()
	closed     bool
}

type hlsContinuousRendition struct {
	mu       sync.Mutex
	epoch    *hlsContinuousEpoch
	segments map[int][]byte
	order    []int
}

type hlsContinuousEpoch struct {
	cancel    context.CancelFunc
	reader    io.Closer
	segmenter hlsEpochSegmenter
	next      int
}

type hlsEpochSegmenter interface {
	Next(startSec, endSec float64) ([]byte, error)
	Close()
}

func newHLSGenerationManager() *hlsGenerationManager {
	manager := &hlsGenerationManager{sessions: make(map[string]*hlsGeneration)}
	go manager.reapLoop()
	return manager
}

func newOpaqueID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes[:]), nil
}

func hlsGenerationKey(sid, hashHex, fileIndex string) string {
	return sid + "\x00" + hashHex + "\x00" + fileIndex
}

// open returns the stable generation for this player/file. A legacy client without sid receives a
// server-generated sid which is embedded into every URI in the returned master playlist.
func (m *hlsGenerationManager) open(sid, hashHex, fileIndex string) (string, string, error) {
	if len(sid) > 128 {
		return "", "", errors.New("hls session id is too long")
	}
	if sid == "" {
		var err error
		sid, err = newOpaqueID()
		if err != nil {
			return "", "", err
		}
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(now)
	key := hlsGenerationKey(sid, hashHex, fileIndex)
	if generation := m.sessions[key]; generation != nil {
		generation.lastAccess = now
		return sid, generation.id, nil
	}
	id, err := newOpaqueID()
	if err != nil {
		return "", "", err
	}
	m.sessions[key] = &hlsGeneration{
		id:         id,
		sid:        sid,
		hash:       hashHex,
		file:       fileIndex,
		lastAccess: now,
		renditions: make(map[string]*hlsContinuousRendition),
		cleanups:   make(map[string]func()),
	}
	return sid, id, nil
}

func (m *hlsGenerationManager) get(sid, generationID, hashHex, fileIndex string) (*hlsGeneration, error) {
	if sid == "" || len(sid) > 128 || len(generationID) != 32 {
		return nil, errHLSGenerationExpired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	generation := m.sessions[hlsGenerationKey(sid, hashHex, fileIndex)]
	if generation == nil || generation.id != generationID {
		return nil, errHLSGenerationExpired
	}
	generation.lastAccess = time.Now()
	return generation, nil
}

func (m *hlsGenerationManager) rendition(generation *hlsGeneration, key string) *hlsContinuousRendition {
	m.mu.Lock()
	defer m.mu.Unlock()
	rendition := generation.renditions[key]
	if rendition == nil {
		rendition = &hlsContinuousRendition{segments: make(map[int][]byte)}
		generation.renditions[key] = rendition
	}
	return rendition
}

func (m *hlsGenerationManager) reapLocked(now time.Time) {
	for key, generation := range m.sessions {
		if now.Sub(generation.lastAccess) <= hlsGenerationTTL {
			continue
		}
		delete(m.sessions, key)
		generation.close()
	}
}

func (m *hlsGenerationManager) dropHash(hashHex string) {
	m.mu.Lock()
	for key, generation := range m.sessions {
		if generation.hash == hashHex {
			delete(m.sessions, key)
			generation.close()
		}
	}
	m.mu.Unlock()
}

func (m *hlsGenerationManager) dropSession(sid string) {
	m.mu.Lock()
	for key, generation := range m.sessions {
		if generation.sid == sid {
			delete(m.sessions, key)
			generation.close()
		}
	}
	m.mu.Unlock()
}

func (m *hlsGenerationManager) reapLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		m.mu.Lock()
		m.reapLocked(now)
		m.mu.Unlock()
	}
}

func (g *hlsGeneration) close() {
	g.cleanupMu.Lock()
	if g.closed {
		g.cleanupMu.Unlock()
		return
	}
	g.closed = true
	cleanups := make([]func(), 0, len(g.cleanups))
	for _, cleanup := range g.cleanups {
		cleanups = append(cleanups, cleanup)
	}
	g.cleanups = nil
	g.cleanupMu.Unlock()

	for _, rendition := range g.renditions {
		rendition.mu.Lock()
		rendition.closeEpoch()
		rendition.mu.Unlock()
	}
	for _, cleanup := range cleanups {
		cleanup()
	}
}

func (g *hlsGeneration) addCleanup(key string, cleanup func()) bool {
	g.cleanupMu.Lock()
	if g.closed {
		g.cleanupMu.Unlock()
		cleanup()
		return false
	}
	g.cleanups[key] = cleanup
	g.cleanupMu.Unlock()
	return true
}

func (g *hlsGeneration) isClosed() bool {
	g.cleanupMu.Lock()
	defer g.cleanupMu.Unlock()
	return g.closed
}

func (r *hlsContinuousRendition) closeEpoch() {
	if r.epoch == nil {
		return
	}
	r.epoch.cancel()
	r.epoch.segmenter.Close()
	_ = r.epoch.reader.Close()
	r.epoch = nil
}

func (r *hlsContinuousRendition) put(index int, data []byte) {
	r.segments[index] = append([]byte(nil), data...)
	r.order = append(r.order, index)
	for len(r.order) > hlsGenerationCacheSize {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.segments, oldest)
	}
}

// continuousSegment serves one segment from the generation's sequential media pipeline. A far
// request is a seek: the old epoch is canceled and a new one starts directly at the requested segment.
func (h *HandlerContext) continuousSegment(
	ctx context.Context,
	generation *hlsGeneration,
	renditionKey string,
	hashHex, fileIndex string,
	streamIndex int,
	transcodeVideo bool,
	sl *segList,
	index int,
) ([]byte, error) {
	rendition := h.hlsGenerations.rendition(generation, renditionKey)
	rendition.mu.Lock()
	defer rendition.mu.Unlock()
	if generation.isClosed() {
		return nil, errHLSGenerationExpired
	}

	if data := rendition.segments[index]; data != nil {
		return append([]byte(nil), data...), nil
	}
	if rendition.epoch == nil || index < rendition.epoch.next || index > rendition.epoch.next+hlsMaxSequentialCatchup {
		rendition.closeEpoch()
		epochCtx, cancel := context.WithCancel(context.Background())
		reader, _, err := h.openTorrentFileReader(epochCtx, hashHex, fileIndex, storage.ClassPlayback)
		if err != nil {
			cancel()
			return nil, err
		}
		var segmenter hlsEpochSegmenter
		if transcodeVideo {
			segmenter, err = media.NewContinuousVideoSegmenter(epochCtx, reader, streamIndex, sl.srcStart(index))
		} else {
			segmenter, err = media.NewContinuousSegmenter(epochCtx, reader, streamIndex, sl.srcStart(index))
		}
		if err != nil {
			_ = reader.Close()
			cancel()
			return nil, err
		}
		rendition.epoch = &hlsContinuousEpoch{
			cancel:    cancel,
			reader:    reader,
			segmenter: segmenter,
			next:      index,
		}
	}

	for rendition.epoch.next <= index {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := rendition.epoch.next
		data, err := rendition.epoch.segmenter.Next(sl.srcStart(next), sl.srcStart(next)+sl.extinf(next))
		if err != nil {
			rendition.closeEpoch()
			return nil, fmt.Errorf("hls generation %s rendition %s segment %d: %w", generation.id, renditionKey, next, err)
		}
		rendition.put(next, data)
		rendition.epoch.next++
	}
	data := rendition.segments[index]
	if data == nil {
		return nil, fmt.Errorf("hls generation %s did not commit segment %d", generation.id, index)
	}
	return append([]byte(nil), data...), nil
}
