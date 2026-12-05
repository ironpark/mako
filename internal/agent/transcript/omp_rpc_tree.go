package transcript

import (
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
	leaf := j.leaf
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
		line, err := agent.ReadRecord(r, &long)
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
		if err := json.Unmarshal(line, &entry); err != nil {
			return fmt.Errorf("read OMP tree entry at byte %d: %w", j.end, err)
		}
		length := int64(len(line))
		if entry.ID != "" && entry.Type != "session" && entry.Type != "title" {
			j.entries[entry.ID] = ompRecord{
				parent: entry.Parent, start: j.end, size: length,
				visible: entry.Type == "message" || entry.Type == "compaction" || entry.Type == "branch_summary",
			}
			j.leaf = entry.ID
			if entry.Leaf != nil {
				j.leaf = ""
				if err := json.Unmarshal(entry.Leaf, &j.leaf); err != nil {
					return fmt.Errorf("read active OMP leaf: %w", err)
				}
			}
			if j.leaf == entry.ID {
				j.lastOwnLeaf = entry.ID
			}
		}
		j.end += length
	}
}

func (j *ompJournal) readBranch(f *os.File, a agent.Logs, leaf string, span Span) (window, error) {
	tools, _ := a.(agent.Tools)
	r := logRead{dec: a.NewDecoder(), tools: tools, start: span.After}
	var branch []ompRecord
	var length int64
	for id, n := leaf, 0; id != ""; n++ {
		if n >= len(j.entries) {
			return window{}, errors.New("cycle in OMP transcript tree")
		}
		e, exists := j.entries[id]
		if !exists {
			return window{}, fmt.Errorf("missing OMP transcript entry %q", id)
		}
		id = e.parent
		if !e.visible || span.Before > 0 && e.start >= span.Before || e.start < span.After {
			continue
		}
		if length > 0 && length+e.size > maxRead {
			r.truncated, r.start = true, branch[len(branch)-1].start
			break
		}
		length += e.size
		branch = append(branch, e)
	}
	var buf []byte
	for i := len(branch) - 1; i >= 0; i-- {
		e := branch[i]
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
	return r.window(), nil
}
