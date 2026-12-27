package transcript

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompJournal struct {
	path        string
	stat        os.FileInfo
	entries     map[string]ompRecord
	end         int64
	leaf        string
	lastOwnLeaf string
	// live is the last read of the latest messages, of the branch ending at
	// liveLeaf, which the next goes on with when the branch grew from there.
	live     *logRead
	liveLeaf string
}

type ompRecord struct {
	parent      string
	start, size int64
	visible     bool
}

type ompLiveLeaf struct {
	stat os.FileInfo
	id   string
}

// SetOMPTreeLeaf selects the live RPC leaf until the journal records a later change.
// Plain navigate_tree moves the in-memory leaf without appending anything.
func (c *Cache) SetOMPTreeLeaf(id string, stat os.FileInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ompLeaf = ompLiveLeaf{stat: stat, id: id}
	c.stat = nil
}

// ReadOMPTree reads just the active branch, retaining physical byte offsets for paging.
func (c *Cache) ReadOMPTree(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	a, ok := logsFor(info.GetAgent(), path)
	out := &protocol.Chat{Supported: ok, Conversation: info.GetConversationId()}
	if err := homefs.CheckConfined(path); err != nil {
		return out, err
	}
	stat, err := homefs.Stat(path)
	if err != nil {
		return out, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readAt = time.Now()
	if span == (Span{}) && ompSameStat(c.stat, stat) && c.chat.GetConversation() == info.GetConversationId() {
		if slices.ContainsFunc(c.chat.GetAgents(), (*protocol.SubAgent).GetRunning) {
			if agents := c.agents.Read(path, c.chat.GetMessages()); !slices.EqualFunc(agents, c.chat.GetAgents(), protocol.Same) {
				c.chat = withAgents(c.chat, agents)
			}
		}
		return c.chat, nil
	}
	if err := verify(a, ok, info, path); err != nil {
		return out, err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !os.SameFile(stat, opened) {
		return out, errors.New("OMP transcript changed while opening it")
	}
	if c.omp == nil || c.omp.path != path || c.omp.stat == nil || !os.SameFile(c.omp.stat, stat) ||
		stat.Size() < c.omp.stat.Size() || stat.Size() == c.omp.stat.Size() && !stat.ModTime().Equal(c.omp.stat.ModTime()) {
		c.omp = &ompJournal{path: path, entries: make(map[string]ompRecord)}
	}
	j := c.omp
	if err := j.scan(f, stat); err != nil {
		c.omp = nil
		return out, err
	}
	leaf := j.activeLeaf()
	if c.ompLeaf.stat != nil && os.SameFile(c.ompLeaf.stat, stat) && c.ompLeaf.stat.Size() == stat.Size() {
		if _, ok := j.entries[c.ompLeaf.id]; c.ompLeaf.id == "" || ok {
			leaf = c.ompLeaf.id
		}
	}
	if _, ok := j.entries[leaf]; leaf != "" && !ok {
		leaf = j.lastOwnLeaf
	}
	w, err := j.readBranch(f, a, leaf, span)
	if err != nil {
		return out, err
	}
	w.fill(out)
	if c.agents == nil || c.chat.GetConversation() != info.GetConversationId() {
		c.agents = newSubAgents(a)
	}
	out.Usage = c.usage.read(path, a)
	out.Agents = c.agents.Read(path, out.Messages)
	if span == (Span{}) {
		c.stat, c.chat = stat, out
	}
	return out, nil
}

func ompSameStat(a, b os.FileInfo) bool {
	return a != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (j *ompJournal) scan(f *os.File, stat os.FileInfo) error {
	return j.scanCtx(context.Background(), f, stat)
}

func (j *ompJournal) scanCtx(ctx context.Context, f *os.File, stat os.FileInfo) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ompSameStat(j.stat, stat) {
		return nil
	}
	if _, err := f.Seek(j.end, io.SeekStart); err != nil {
		return err
	}
	r := agent.BorrowReader(io.LimitReader(f, stat.Size()-j.end))
	var long []byte
	defer func() { agent.GiveBack(r, long) }()
	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := agent.ReadRecord(r, &long)
		if n, ok := agent.SkippedRecord(err); ok {
			j.end += n // an entry too long to read, as one that is not the tree's
			continue
		}
		if err == io.EOF {
			j.stat = stat
			return nil
		}
		if err != nil {
			return err
		}
		var entry struct {
			Type   string          `json:"type"`
			ID     string          `json:"id"`
			Parent string          `json:"parentId"`
			Leaf   json.RawMessage `json:"activeLeafId"`
		}
		length := int64(len(line))
		leaf := ""
		err = json.Unmarshal(line, &entry)
		if err == nil && entry.Leaf != nil {
			err = json.Unmarshal(entry.Leaf, &leaf)
		}
		if err != nil {
			j.end += length // no entry, as one OMP was writing when it stopped
			continue
		}
		if entry.ID != "" && entry.Type != "session" && entry.Type != "title" {
			if _, again := j.entries[entry.ID]; again {
				j.live = nil // it may have read the entry this one replaces
			}
			j.entries[entry.ID] = ompRecord{
				parent: entry.Parent, start: j.end, size: length,
				visible: entry.Type == "message" || entry.Type == "compaction" || entry.Type == "branch_summary",
			}
			j.leaf = entry.ID
			if entry.Leaf != nil {
				j.leaf = leaf
			}
			if j.leaf == entry.ID {
				j.lastOwnLeaf = entry.ID
			}
		}
		j.end += length
	}
}

// readBranch reads span of the branch ending at leaf. The latest messages
// are read on from the last read of them while leaf comes after its own.
func (j *ompJournal) readBranch(f *os.File, a agent.Logs, leaf string, span Span) (window, error) {
	latest := span == (Span{})
	var r *logRead
	if latest {
		r, j.live = j.live, nil // until this read is done
	}
	var branch []ompRecord
	var length int64
	start, truncated, readOn := span.After, false, false
	for id, n := leaf, 0; id != ""; n++ {
		if readOn = r != nil && id == j.liveLeaf; readOn {
			break
		}
		e, exists := j.entries[id]
		if !exists && n > 0 {
			truncated = true // the journal lost it, and what came before
			break
		}
		if !exists {
			return window{}, fmt.Errorf("missing OMP transcript entry %q", id)
		}
		if n >= len(j.entries) {
			return window{}, errors.New("cycle in OMP transcript tree")
		}
		id = e.parent
		if !e.visible || span.Before > 0 && e.start >= span.Before || e.start < span.After {
			continue
		}
		if length > 0 && length+e.size > maxRead {
			truncated, start = true, branch[len(branch)-1].start
			break
		}
		length += e.size
		branch = append(branch, e)
	}
	if !readOn {
		tools, _ := a.(agent.Tools)
		r = &logRead{dec: a.NewDecoder(), tools: tools, start: start, truncated: truncated}
	}
	var buf []byte
	for _, e := range slices.Backward(branch) {
		if cap(buf) < int(e.size) {
			buf = make([]byte, e.size)
		}
		buf = buf[:e.size]
		if _, err := f.ReadAt(buf, e.start); err != nil {
			return window{}, err
		}
		r.pos = e.start + e.size
		r.add(e.start, r.dec.Line(buf))
	}
	if latest {
		j.live, j.liveLeaf = r, leaf
	}
	return r.window(), nil
}

// ReadAllOMPBranch reads the active tree branch (root to leaf) from a verified
// OMP RPC transcript, applying the handoff byte and message bounds while
// preserving Turn 1 when truncated. When leaf is empty, it uses the journal's
// recorded active leaf.
func ReadAllOMPBranch(info *protocol.SessionInfo, path, leaf string) (msgs []*protocol.ChatMessage, truncated bool, err error) {
	return readAllOMPBranchWithLimits(info, path, leaf, maxHandoffLogRead, maxHandoffHeadRead, maxHandoffMessages)
}

// ReadFullOMPBranchSequential reads the active OMP branch sequentially from
// root to leaf without head+tail byte eliding, honoring ctx cancellation. When
// anchor is non-nil, folding of messages, tool results, goals, and model usage
// stops strictly BEFORE user turn T's record so zero post-cutoff state can
// leak into turns < T, while preserving raw un-truncated user turn text (up to
// MaxBranchDraftBytes) for anchor hashing and draft seeding.
func ReadFullOMPBranchSequential(ctx context.Context, info *protocol.SessionInfo, path, leaf string, anchor *BranchAnchor) (SequentialSegment, error) {
	if ctx != nil && ctx.Err() != nil {
		return SequentialSegment{}, ctx.Err()
	}
	a, ok := logsFor(info.GetAgent(), path)
	if err := homefs.CheckConfined(path); err != nil {
		return SequentialSegment{}, err
	}
	stat, err := homefs.Stat(path)
	if err != nil {
		return SequentialSegment{}, err
	}
	if err := verify(a, ok, info, path); err != nil {
		return SequentialSegment{}, err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return SequentialSegment{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return SequentialSegment{}, err
	}
	if !os.SameFile(stat, opened) {
		return SequentialSegment{}, errors.New("OMP transcript changed while opening it")
	}
	j := &ompJournal{path: path, entries: make(map[string]ompRecord)}
	if err := j.scanCtx(ctx, f, opened); err != nil {
		return SequentialSegment{}, err
	}
	if leaf == "" {
		leaf = j.activeLeaf()
	}
	branch, cut, err := j.collectBranch(leaf)
	if err != nil {
		return SequentialSegment{}, err
	}

	dec := a.NewDecoder()
	fold := newBranchFold(a, info.GetConversationId(), anchor)
	fold.truncated = cut
	if fold.stop {
		return fold.finish()
	}
	var buf []byte
	for _, e := range branch {
		if ctx != nil && ctx.Err() != nil {
			return SequentialSegment{}, ctx.Err()
		}
		if cap(buf) < int(e.size) {
			buf = make([]byte, e.size)
		}
		buf = buf[:e.size]
		if _, err := f.ReadAt(buf, e.start); err != nil {
			return SequentialSegment{}, err
		}
		fold.takeRecord(buf, dec.Line(buf))
		if fold.stop {
			break
		}
	}
	return fold.finish()
}

func readAllOMPBranchWithLimits(info *protocol.SessionInfo, path, leaf string, maxBytes, maxHeadBytes int64, maxMessages int) ([]*protocol.ChatMessage, bool, error) {
	a, ok := logsFor(info.GetAgent(), path)
	if err := homefs.CheckConfined(path); err != nil {
		return nil, false, err
	}
	stat, err := homefs.Stat(path)
	if err != nil {
		return nil, false, err
	}
	if err := verify(a, ok, info, path); err != nil {
		return nil, false, err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !os.SameFile(stat, opened) {
		return nil, false, errors.New("OMP transcript changed while opening it")
	}
	j := &ompJournal{path: path, entries: make(map[string]ompRecord)}
	if err := j.scan(f, opened); err != nil {
		return nil, false, err
	}
	if leaf == "" {
		leaf = j.activeLeaf()
	}
	branch, cut, err := j.collectBranch(leaf)
	if err != nil {
		return nil, false, err
	}
	if len(branch) == 0 {
		return nil, cut, nil
	}

	if maxBytes <= 0 {
		maxBytes = maxHandoffLogRead
	}
	maxHeadBytes = min(maxHeadBytes, maxBytes)

	var totalBytes int64
	for _, e := range branch {
		totalBytes += e.size
	}

	var messages []*protocol.ChatMessage
	var truncated bool
	if totalBytes <= maxBytes {
		messages, truncated, _, _, err = decodeOMPBranchRecords(f, a, branch, false)
		if err != nil {
			return nil, truncated, err
		}
	} else {
		truncated = true
		headEnd := 0
		var headBytes int64
		for headEnd < len(branch) && headBytes+branch[headEnd].size <= maxHeadBytes {
			headBytes += branch[headEnd].size
			headEnd++
		}
		headMsgs, headTrunc, headStopIdx, headSawSecondUser, err := decodeOMPBranchRecords(f, a, branch[:headEnd], true)
		if err != nil {
			return nil, true, err
		}
		tailStart := len(branch)
		var tailBytes int64
		for tailStart > headStopIdx {
			e := branch[tailStart-1]
			if tailBytes > 0 && tailBytes+e.size > maxBytes {
				break
			}
			tailBytes += e.size
			tailStart--
		}
		tailMsgs, tailTrunc, _, _, err := decodeOMPBranchRecords(f, a, branch[tailStart:], false)
		if err != nil {
			return nil, true, err
		}
		truncated = truncated || headTrunc || tailTrunc

		firstTailUser := -1
		for i, m := range tailMsgs {
			if m.GetRole() == "user" {
				firstTailUser = i
				break
			}
		}
		switch {
		case tailStart == headStopIdx && !headSawSecondUser:
			messages = append(headMsgs, tailMsgs...)
		case firstTailUser >= 0:
			messages = append(headMsgs, tailMsgs[firstTailUser:]...)
		case len(headMsgs) == 0:
			messages = tailMsgs
		case !headSawSecondUser:
			messages = append(headMsgs, tailMsgs...)
		default:
			messages = headMsgs
		}
	}

	if maxMessages > 0 && len(messages) > maxMessages {
		var trimmed bool
		messages, trimmed = trimHandoffMessages(messages, maxMessages)
		if trimmed {
			truncated = true
		}
	}
	return messages, truncated || cut, nil
}

func (j *ompJournal) activeLeaf() string {
	leaf := j.leaf
	if _, ok := j.entries[leaf]; leaf != "" && !ok {
		leaf = j.lastOwnLeaf
	}
	return leaf
}

// collectBranch is the visible entries of the branch ending at leaf, oldest
// first. cut says that the journal lost an entry of it, a line torn as OMP
// wrote it, and with it what came before: the branch is what follows.
func (j *ompJournal) collectBranch(leaf string) (branch []ompRecord, cut bool, err error) {
	for id, n := leaf, 0; id != ""; n++ {
		e, exists := j.entries[id]
		if !exists && n > 0 {
			cut = true
			break
		}
		if !exists {
			return nil, false, fmt.Errorf("missing OMP transcript entry %q", id)
		}
		if n >= len(j.entries) {
			return nil, false, errors.New("cycle in OMP transcript tree")
		}
		id = e.parent
		if !e.visible {
			continue
		}
		branch = append(branch, e)
	}
	slices.Reverse(branch)
	return branch, cut, nil
}

func decodeOMPBranchRecords(f *os.File, a agent.Logs, records []ompRecord, stopAtSecondUser bool) (messages []*protocol.ChatMessage, truncated bool, stopIdx int, sawSecondUser bool, err error) {
	if len(records) == 0 {
		return nil, false, 0, false, nil
	}
	dec := a.NewDecoder()
	tools, _ := a.(agent.Tools)
	calls := map[string]int{}
	seenUsers := 0
	var buf []byte
	for i, e := range records {
		if cap(buf) < int(e.size) {
			buf = make([]byte, e.size)
		}
		buf = buf[:e.size]
		if _, err := f.ReadAt(buf, e.start); err != nil {
			return nil, truncated, i, false, err
		}
		for _, m := range dec.Line(buf) {
			if stopAtSecondUser && m.GetRole() == "user" {
				seenUsers++
				if seenUsers == 2 {
					return messages, truncated, i, true, nil
				}
			}
			for _, s := range []*string{&m.Text, &m.Result} {
				if len(*s) > maxText {
					*s = trimUTF8(*s, maxText) + "\n…"
					truncated = true
				}
			}
			if m.GetRole() == "tool" && m.GetOutput() && m.GetId() != "" {
				if idx, ok := calls[m.GetId()]; ok && idx < len(messages) {
					call := messages[idx]
					call.Result, call.Error, call.ExitCode, call.Pending = m.GetText(), m.GetError(), m.ExitCode, false
					call.Detail = cmp.Or(call.GetDetail(), m.GetDetail())
					call.Images = append(call.Images, m.GetImages()...)
					if tools != nil {
						res, exit := tools.Output(call.GetKind(), call.GetResult())
						call.Result = res
						if exit >= 0 {
							ec := int32(exit)
							call.ExitCode = &ec
						}
					}
					continue
				}
			}
			if m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
				calls[m.GetId()] = len(messages)
				m.Pending = m.GetResult() == ""
			}
			messages = append(messages, m)
		}
	}
	return messages, truncated, len(records), false, nil
}
