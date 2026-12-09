package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const feedEntries = 1000

// errBadPosition is a feed position that does not parse.
var errBadPosition = errors.New("feed position does not parse")

// requestFeed is the most recent completions, each what its usage record
// carries plus a sequence and its completion time. it is bounded and lost on
// restart, so a reader's position can outlive what it names; a read then says
// there was a gap.
type requestFeed struct {
	mu      sync.Mutex
	boot    string // 8 random hex characters, made at gateway start
	next    uint64 // sequence of the next entry, from 1
	entries ring[feedEntry]
}

type feedEntry struct {
	seq uint64
	at  time.Time
	rec usageRecord
}

// feedPage is one read: entries oldest first, the position to ask from next
// time, and whether entries were missed since the position asked from.
type feedPage struct {
	entries []feedEntry
	next    string
	gap     bool
}

func newRequestFeed() *requestFeed {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("read random boot id: %v", err))
	}
	return &requestFeed{boot: hex.EncodeToString(b), next: 1, entries: newRing[feedEntry](feedEntries)}
}

func (f *requestFeed) add(at time.Time, rec usageRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries.push(feedEntry{seq: f.next, at: at, rec: rec})
	f.next++
}

func (f *requestFeed) position(seq uint64) string {
	return f.boot + "-" + strconv.FormatUint(seq, 10)
}

func parsePosition(position string) (boot string, seq uint64, err error) {
	boot, digits, ok := strings.Cut(position, "-")
	if !ok || boot == "" {
		return "", 0, errBadPosition
	}
	seq, err = strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return "", 0, errBadPosition
	}
	return boot, seq, nil
}

// read returns up to limit entries following after, oldest first. with no
// position it returns the most recent entries. a position from another boot,
// or one whose next entry has been dropped, is a gap, and the answer starts
// from the oldest entry held.
func (f *requestFeed) read(after string, limit int) (feedPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	held := f.entries.len()
	var oldest uint64
	if held > 0 {
		oldest = f.entries.at(0).seq
	}

	var page feedPage
	from := 0 // index into the ring
	if after == "" {
		from = max(held-limit, 0)
	} else {
		boot, seq, err := parsePosition(after)
		if err != nil {
			return feedPage{}, err
		}
		switch {
		case boot != f.boot:
			page.gap = true
		case held > 0 && seq+1 < oldest:
			page.gap = true
		case held == 0 || seq+1 >= f.next:
			from = held // nothing newer
		default:
			from = int(seq + 1 - oldest)
		}
	}

	for i := from; i < held && len(page.entries) < limit; i++ {
		page.entries = append(page.entries, f.entries.at(i))
	}

	switch {
	case len(page.entries) > 0:
		page.next = f.position(page.entries[len(page.entries)-1].seq)
	case after != "" && !page.gap:
		page.next = after
	default:
		page.next = f.position(f.next - 1)
	}
	return page, nil
}
