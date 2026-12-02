package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
)

// claudeDesktopCompaction is a compaction as Claude Desktop sends it: the
// compaction's system prompt, a tool call and its result, and the ask in
// the last user message. result bytes are the tool's output.
func claudeDesktopCompaction(said string, result int) string {
	return `{"model":"group/g","max_tokens":8192,"stream":false,` +
		`"system":[{"type":"text","text":"You are a helpful AI assistant tasked with summarizing conversations."}],` +
		`"messages":[` +
		`{"role":"user","content":` + quote(said) + `},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"big.txt"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + quote(strings.Repeat("a", result)) + `}]},` +
		`{"role":"user","content":"Your task is to create a detailed summary of the conversation so far, paying close attention to the user's explicit requests."}]}`
}

// A compaction larger than the widest member is clipped to it: the tool
// results go, the conversation and the ask stay, and the compacting rule's
// model is the one asked (#8080).
func TestCompactionUnderFitsTheWidestMember(t *testing.T) {
	body := []byte(claudeDesktopCompaction("keep-this-request", 1<<20))
	req, err := parse(provider.Anthropic, body)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 64000
	if estimate(req) <= limit {
		t.Fatalf("the fixture is %d tokens, not over %d", estimate(req), limit)
	}
	out, ok := compactionUnder(provider.Anthropic, body, limit)
	if !ok {
		t.Fatal("the compaction was not clipped")
	}
	r, err := parse(provider.Anthropic, out)
	if err != nil {
		t.Fatalf("clipped body doesn't parse: %v", err)
	}
	if estimate(r) > limit {
		t.Fatalf("clipped body is %d tokens, over %d", estimate(r), limit)
	}
	if !strings.Contains(string(out), "keep-this-request") || !strings.Contains(string(out), "detailed summary") {
		t.Fatal("the conversation or the ask was clipped")
	}
	if strings.Contains(string(out), strings.Repeat("a", 100000)) {
		t.Fatal("a long tool result was kept whole")
	}
	if !strings.Contains(string(out), "clipped for compaction") {
		t.Fatalf("the clipped result carries no note: %.400s", out)
	}
}

// A compaction whose images and documents are the bulk keeps the
// conversation, with the images and files as notes.
func TestCompactionUnderNotesImagesAndDocuments(t *testing.T) {
	body := []byte(`{"model":"group/g","max_tokens":8192,` +
		`"system":"You are a helpful AI assistant tasked with summarizing conversations.",` +
		`"messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 1<<20) + `"}},` +
		`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + strings.Repeat("b", 1<<20) + `"}},` +
		`{"type":"text","text":"keep-this"}]},` +
		`{"role":"user","content":"Your task is to create a detailed summary of the conversation so far."}]}`)
	out, ok := compactionUnder(provider.Anthropic, body, 64000)
	if !ok {
		t.Fatal("the compaction was not clipped")
	}
	r, err := parse(provider.Anthropic, out)
	if err != nil {
		t.Fatalf("clipped body doesn't parse: %v", err)
	}
	if estimate(r) > 64000 {
		t.Fatalf("clipped body is %d tokens", estimate(r))
	}
	if !strings.Contains(string(out), compactImageNote) || !strings.Contains(string(out), compactFileNote) || !strings.Contains(string(out), "keep-this") {
		t.Fatalf("image, document or conversation missing: %.400s", out)
	}
}

// A compaction whose compacting rule's model takes it is left alone; one
// that no compacting rule's model takes is the case to clip.
func TestCompactionNeedsTrimOnlyWhenNoCompactingModelFits(t *testing.T) {
	fresh(t)
	if err := provider.Save(provider.Provider{ID: "wide", Name: "wide", Key: "k", Models: []string{"wide"}, Chat: "http://wide.test/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive("wide", "http://wide.test/v1", []catalog.Model{{ID: "wide", Context: 200000}}); err != nil {
		t.Fatal(err)
	}
	g := provider.Group{Name: "G", Members: []string{"wide/wide"}, Rules: []provider.Rule{{Use: "wide/wide", Compact: true}}}
	ms := []provider.Member{{ID: "wide/wide", Provider: provider.Provider{ID: "wide"}, Model: "wide"}}
	for _, tc := range []struct {
		result int
		want   bool
	}{{4000, false}, {1 << 20, true}} {
		req, err := parse(provider.Anthropic, []byte(claudeDesktopCompaction("x", tc.result)))
		if err != nil {
			t.Fatal(err)
		}
		if got := compactionNeedsTrim(g, ms, req); got != tc.want {
			t.Fatalf("%d bytes: needs trim %v, want %v", tc.result, got, tc.want)
		}
	}
}

// What is not a compaction, or a compaction whose conversation alone is
// over, goes as it came.
func TestCompactionUnderLeavesBodiesItCannotFit(t *testing.T) {
	plain := `{"model":"group/g","system":"You are a coding agent.",` +
		`"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"` + strings.Repeat("a", 1<<20) + `"}]}]}`
	if out, ok := compactionUnder(provider.Anthropic, []byte(plain), 64000); ok || string(out) != plain {
		t.Fatal("a plain request was clipped")
	}
	chat := `{"model":"group/g","max_tokens":8192,` +
		`"system":"You are a helpful AI assistant tasked with summarizing conversations.",` +
		`"messages":[{"role":"user","content":` + quote(strings.Repeat("a", 1<<20)) + `},` +
		`{"role":"user","content":"Your task is to create a detailed summary of the conversation so far."}]}`
	if out, ok := compactionUnder(provider.Anthropic, []byte(chat), 64000); ok || string(out) != chat {
		t.Fatal("a compaction whose conversation alone is over was clipped")
	}
	if out, ok := compactionUnder(provider.Chat, []byte(claudeDesktopCompaction("x", 1<<20)), 64000); ok || !strings.Contains(string(out), "tool_result") {
		t.Fatal("a Chat body was treated as an Anthropic one")
	}
}

// lastBody is the last request ruleUp was sent, for a test to read once its
// request is done.
func (u *ruleUp) lastBody() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last
}

// compactionGroup is a group of a narrow Chat model (64k) and a wide one
// (200k), with a compacting rule that names the wide one.
func compactionGroup(t *testing.T) (*Server, *ruleUp, *ruleUp) {
	t.Helper()
	fresh(t)
	narrow, wide := &ruleUp{key: "narrow"}, &ruleUp{key: "wide"}
	for _, x := range []struct {
		id  string
		up  *ruleUp
		ctx int
	}{
		{"narrow", narrow, 64000},
		{"wide", wide, 200000},
	} {
		srv := httptest.NewServer(x.up)
		t.Cleanup(srv.Close)
		if err := provider.Save(provider.Provider{ID: x.id, Name: x.id, Key: "k" + x.id, Models: []string{x.id}, Chat: srv.URL + "/v1"}); err != nil {
			t.Fatal(err)
		}
		if err := catalog.SaveLive(x.id, srv.URL+"/v1", []catalog.Model{{ID: x.id, Context: x.ctx}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"narrow/narrow", "wide/wide"},
		Routing: provider.Ordered, Rules: []provider.Rule{{Use: "wide/wide", Compact: true}}}); err != nil {
		t.Fatal(err)
	}
	return New(), wide, narrow
}

// The gateway trims the compaction before it routes it, so the rule's model
// answers it instead of the group's order reaching a member that cannot
// take it (#8080).
func TestCompactionTrimmedBeforeRouting(t *testing.T) {
	s, wide, narrow := compactionGroup(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(claudeDesktopCompaction("keep-this-request", 1<<20)))
	req.Header.Set("x-session-id", "s1")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %.400s", rec.Code, rec.Body.String())
	}
	if wide.n() != 1 || narrow.n() != 0 {
		t.Fatalf("wide %d narrow %d", wide.n(), narrow.n())
	}
	sent := wide.lastBody()
	if !strings.Contains(sent, "keep-this-request") || !strings.Contains(sent, "clipped for compaction") {
		t.Fatalf("the wide member got the untrimmed compaction: %.400s", sent)
	}
	if strings.Contains(sent, strings.Repeat("a", 100000)) {
		t.Fatal("the wide member got a tool result whole")
	}
	if len(sent) > 200000 {
		t.Fatalf("the wide member got %d bytes", len(sent))
	}
	r := lastRoute(s)
	if r.Rule == nil || !r.Rule.Compact || r.Rule.N != 1 {
		t.Fatalf("routing: %+v", r.Rule)
	}
}
