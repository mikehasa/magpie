package gateway

import (
	"encoding/json"
	"sort"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/provider"
)

// A compaction asks a model to summarize the conversation. Its prompt is
// the whole conversation, so it is the largest request an agent makes; when
// it is larger than the group's widest member, every member that a
// compacting rule names is passed over for room, and the group's order may
// reach a member that cannot take it at all (#8080: Claude Desktop's
// /compact of a conversation whose tool results ran to 2.58M tokens fell
// through to a Claude Code account whose bridge holds 200K).
//
// The summary needs what was said, not every byte a tool read: the files
// and images its tools read in, and their other output, are what make such
// a prompt that large. compactionUnder clips those, and turns images and
// documents into one-line notes, so the compaction fits the window the
// group does have.

// compactToolKeep is how many bytes of each tool result a compaction keeps:
// its first and last half, never cutting a character in half. A second pass
// at 0 replaces the longest ones with a note when the clipped body is still
// over.
const compactToolKeep = 1200

const (
	compactClipNote  = "\n…[clipped for compaction]…\n"
	compactToolNote  = "[tool output omitted for compaction]"
	compactImageNote = "[image omitted for compaction]"
	compactFileNote  = "[file omitted for compaction]"
)

// compactionNeedsTrim is whether every model the group's compacting rules
// name is known and takes less than the request: the case a compacting
// rule's model is passed over for room and the group's order takes the
// compaction somewhere that may not fit it. A rule with a model that takes
// the request, or one whose window isn't known, leaves the body as it came.
func compactionNeedsTrim(g provider.Group, ms []provider.Member, req *Request) bool {
	ctx := memberContexts(ms)
	tokens := estimate(req)
	compact := false
	for _, r := range g.Rules {
		if !r.Compact {
			continue
		}
		compact = true
		if len(r.Uses()) == 0 {
			return false
		}
		for _, u := range r.Uses() {
			if c := ctx[u]; c == 0 || c >= tokens {
				return false
			}
		}
	}
	return compact
}

// compactionLimit is the most tokens a compaction may carry to fit the
// widest member of ms, with room kept for the summary itself. 0 when no
// member's window is known.
func compactionLimit(ms []provider.Member, req *Request) int {
	most := 0
	for _, c := range memberContexts(ms) {
		if c > most {
			most = c
		}
	}
	if most == 0 {
		return 0
	}
	room := req.MaxTokens
	if room < 8192 {
		room = 8192
	}
	if room >= most {
		return 0
	}
	return most - room
}

// compactionUnder is body, an Anthropic compaction request, with its tool
// results clipped and its images and documents noted, when that brings its
// estimate within limit: first keeping compactToolKeep bytes of each tool
// result, then a note in its place. Any other body, one that isn't a
// compaction, or one still over, as it came.
func compactionUnder(proto provider.Protocol, body []byte, limit int) ([]byte, bool) {
	if proto != provider.Anthropic || limit <= 0 {
		return body, false
	}
	req, err := parse(proto, body)
	if err != nil || !compacting(req) || estimate(req) <= limit {
		return body, false
	}
	for _, keep := range []int{compactToolKeep, 0} {
		edits := compactionEdits(body, keep)
		if len(edits) == 0 {
			continue
		}
		out := applyCompactionEdits(body, edits)
		if !json.Valid(out) {
			continue
		}
		r, err := parse(proto, out)
		if err != nil || estimate(r) > limit {
			continue
		}
		return out, true
	}
	return body, false
}

// compactionEdit replaces body[start:end] with replace.
type compactionEdit struct {
	start, end int
	replace    string
}

// compactionEdits is the edits compactionUnder makes at keep: each tool
// result's text clipped, and each image or document replaced by a note.
// keep 0 replaces every tool result's text with compactToolNote.
func compactionEdits(body []byte, keep int) []compactionEdit {
	var edits []compactionEdit
	add := func(value gjson.Result, replace string) {
		if !at(body, value) || len(replace) >= len(value.Raw) {
			return
		}
		edits = append(edits, compactionEdit{value.Index, value.Index + len(value.Raw), replace})
	}
	addNote := func(value gjson.Result, note string) {
		add(value, `{"type":"text","text":"`+note+`"}`)
	}
	messages := getIn(body, "messages")
	if !messages.IsArray() {
		return nil
	}
	messages.ForEach(func(_, m gjson.Result) bool {
		content := m.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			switch block.Get("type").String() {
			case "image":
				addNote(block, compactImageNote)
			case "document":
				addNote(block, compactFileNote)
			case "tool_result":
				c := block.Get("content")
				if c.Type == gjson.String {
					if clipped, ok := compactClip(c.String(), keep); ok {
						b, _ := json.Marshal(clipped)
						add(c, string(b))
					}
					return true
				}
				if !c.IsArray() {
					return true
				}
				c.ForEach(func(_, part gjson.Result) bool {
					switch part.Get("type").String() {
					case "text":
						t := part.Get("text")
						if clipped, ok := compactClip(t.String(), keep); ok {
							b, _ := json.Marshal(clipped)
							add(t, string(b))
						}
					case "image":
						addNote(part, compactImageNote)
					}
					return true
				})
			}
			return true
		})
		return true
	})
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	return edits
}

// compactClip is text's first and last keep/2 bytes, with a note where the
// middle was, or compactToolNote for keep 0. ok is false when nothing was
// cut.
func compactClip(text string, keep int) (string, bool) {
	if keep <= 0 {
		if text == "" {
			return text, false
		}
		return compactToolNote, true
	}
	if len(text) <= keep {
		return text, false
	}
	half := keep / 2
	headEnd := half
	for headEnd > 0 && !utf8.RuneStart(text[headEnd]) {
		headEnd--
	}
	tailStart := len(text) - half
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return text[:headEnd] + compactClipNote + text[tailStart:], true
}

// applyCompactionEdits is body with edits applied, sorted by start, where
// they don't overlap.
func applyCompactionEdits(body []byte, edits []compactionEdit) []byte {
	var out []byte
	last := 0
	for _, e := range edits {
		if e.start < last || e.end > len(body) {
			continue
		}
		out = append(out, body[last:e.start]...)
		out = append(out, e.replace...)
		last = e.end
	}
	return append(out, body[last:]...)
}
