package terminal

import (
	"sort"
	"sync"
)

// Output stream names. They are part of the HTTP contract (see
// docs/terminal-management-plan.md §4.5) and must stay in sync with the
// desktop renderer.
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
	StreamSystem = "system"
)

// Chunk is one ordered piece of terminal output. Seq is monotonically
// increasing per session and is what the desktop uses as an incremental read
// cursor (GET .../output?after=N). System chunks carry server-authored text
// (the "$ cmd" echo, plus failure markers "[exit N]", "[interrupted]" and
// "[timeout]"; successful commands get no status chunk).
type Chunk struct {
	Seq    int64
	Stream string
	Data   string
}

// outputBuffer is a byte-capped ring of chunks.
//
// It is deliberately chunk-level rather than a byte ring: the HTTP contract
// never returns half a chunk, so eviction must drop whole entries and the
// client can always resume from a chunk boundary (seq). Chunk size itself is
// bounded by pendingWriter (ChunkBytes), so a single chunk always fits inside
// the minimum response limit.
type outputBuffer struct {
	mu       sync.Mutex
	chunks   []Chunk
	bytes    int
	firstSeq int64
	nextSeq  int64
	maxBytes int
}

func newOutputBuffer(maxBytes int) *outputBuffer {
	if maxBytes <= 0 {
		maxBytes = ScrollbackBytes
	}
	return &outputBuffer{firstSeq: 1, nextSeq: 1, maxBytes: maxBytes}
}

// append stores data as the next chunk. Empty writes are ignored so a stream
// that prints nothing does not create zero-length chunks. The stored chunk is
// returned so a writer can publish a matching event.
func (b *outputBuffer) append(stream, data string) (Chunk, bool) {
	if data == "" {
		return Chunk{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	seq := b.nextSeq
	b.nextSeq++
	chunk := Chunk{Seq: seq, Stream: stream, Data: data}
	b.chunks = append(b.chunks, chunk)
	b.bytes += len(data)
	for b.bytes > b.maxBytes && len(b.chunks) > 1 {
		b.bytes -= len(b.chunks[0].Data)
		b.chunks = b.chunks[1:]
	}
	b.firstSeq = b.chunks[0].Seq
	return chunk, true
}

// total reports the bytes currently held in the ring.
func (b *outputBuffer) total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytes
}

// snapshot returns chunks with Seq > after, at most limitBytes of them (at
// least one chunk when any match). truncated reports that the requested
// cursor is older than what the ring still holds, so the caller must repaint
// from firstSeq instead of appending.
func (b *outputBuffer) snapshot(after int64, limitBytes int) (chunks []Chunk, nextAfter, firstSeq int64, truncated bool, total int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	firstSeq = b.firstSeq
	total = b.bytes
	if after < 0 {
		after = 0
	}
	if after < b.firstSeq-1 {
		truncated = true
	}

	start := 0
	if after >= b.firstSeq {
		start = sort.Search(len(b.chunks), func(i int) bool { return b.chunks[i].Seq > after })
	}

	used := 0
	for i := start; i < len(b.chunks); i++ {
		c := b.chunks[i]
		if used > 0 && used+len(c.Data) > limitBytes {
			break
		}
		chunks = append(chunks, c)
		used += len(c.Data)
	}

	nextAfter = after
	if len(chunks) > 0 {
		nextAfter = chunks[len(chunks)-1].Seq
	}
	return chunks, nextAfter, firstSeq, truncated, total
}
