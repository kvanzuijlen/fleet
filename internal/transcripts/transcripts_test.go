package transcripts

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
)

func TestMergeDiffAdditiveNewestLargestWins(t *testing.T) {
	local := fleet.SyncManifest{
		WorkspaceID: "transcript:claude",
		Files: []fleet.FileEntry{
			{Path: "only-local.jsonl", Size: 100, ModTime: 10, SHA256: "aaa"},
			{Path: "same.jsonl", Size: 200, ModTime: 20, SHA256: "bbb"},
			{Path: "local-newer.jsonl", Size: 300, ModTime: 50, SHA256: "ccc1"},
			{Path: "remote-newer.jsonl", Size: 300, ModTime: 40, SHA256: "ddd1"},
			{Path: "same-time-local-bigger.jsonl", Size: 500, ModTime: 60, SHA256: "eee1"},
			{Path: "same-time-remote-bigger.jsonl", Size: 400, ModTime: 60, SHA256: "fff1"},
		},
	}
	remote := fleet.SyncManifest{
		WorkspaceID: "transcript:claude",
		Files: []fleet.FileEntry{
			{Path: "only-remote.jsonl", Size: 150, ModTime: 15, SHA256: "rrr"},
			{Path: "same.jsonl", Size: 200, ModTime: 20, SHA256: "bbb"},
			{Path: "local-newer.jsonl", Size: 250, ModTime: 45, SHA256: "ccc2"},
			{Path: "remote-newer.jsonl", Size: 350, ModTime: 55, SHA256: "ddd2"},
			{Path: "same-time-local-bigger.jsonl", Size: 450, ModTime: 60, SHA256: "eee2"},
			{Path: "same-time-remote-bigger.jsonl", Size: 600, ModTime: 60, SHA256: "fff2"},
		},
	}

	toPush, toPull := MergeDiff(local, remote)

	wantPush := []string{"local-newer.jsonl", "only-local.jsonl", "same-time-local-bigger.jsonl"}
	wantPull := []string{"only-remote.jsonl", "remote-newer.jsonl", "same-time-remote-bigger.jsonl"}

	if len(toPush) != len(wantPush) {
		t.Fatalf("toPush = %v, want %v", toPush, wantPush)
	}
	for i := range wantPush {
		if toPush[i] != wantPush[i] {
			t.Errorf("toPush[%d] = %q, want %q", i, toPush[i], wantPush[i])
		}
	}
	if len(toPull) != len(wantPull) {
		t.Fatalf("toPull = %v, want %v", toPull, wantPull)
	}
	for i := range wantPull {
		if toPull[i] != wantPull[i] {
			t.Errorf("toPull[%d] = %q, want %q", i, toPull[i], wantPull[i])
		}
	}
}

func TestAllowlistRejectsArbitraryPaths(t *testing.T) {
	if _, _, isTr, err := LookupByWorkspaceID("transcript:../.ssh"); !isTr || err == nil {
		t.Fatalf("expected error for disallowed transcript path traversal, got isTr=%v err=%v", isTr, err)
	}
	if _, _, isTr, err := LookupByWorkspaceID("transcript:unknown"); !isTr || err == nil {
		t.Fatalf("expected error for unknown transcript source")
	}
	src, dir, isTr, err := LookupByWorkspaceID("transcript:antigravity-conversations")
	if !isTr || err != nil || src.ID != "antigravity-conversations" || dir == "" {
		t.Fatalf("unexpected lookup result: src=%+v dir=%q isTr=%v err=%v", src, dir, isTr, err)
	}
}

func TestResolveSources(t *testing.T) {
	all, err := ResolveSources([]string{"all"})
	if err != nil || len(all) != 6 {
		t.Fatalf("ResolveSources(all) = %d, err=%v (expected 6 transcript sources, excluding skills)", len(all), err)
	}
	def, err := ResolveSources(nil)
	if err != nil || len(def) != 6 {
		t.Fatalf("ResolveSources(default) = %d, err=%v (expected 6 transcript sources, excluding skills)", len(def), err)
	}
	skills, err := ResolveSources([]string{"skills"})
	if err != nil || len(skills) != 4 {
		t.Fatalf("ResolveSources(skills) = %d, err=%v (expected 4 skill/rule sources)", len(skills), err)
	}
	ag, err := ResolveSources([]string{"antigravity"})
	if err != nil || len(ag) != 3 {
		t.Fatalf("ResolveSources(antigravity) = %d, err=%v (expected brain, conversations, annotations)", len(ag), err)
	}
	if _, err := ResolveSources([]string{"nonexistent"}); err == nil {
		t.Fatalf("expected error on unknown source")
	}
}

type memDirTransport struct {
	name string
	dirs map[string]string // wsID -> host dir
}

func (m *memDirTransport) Name() string { return m.name }
func (m *memDirTransport) Probe(context.Context, fleet.Node) (fleet.CapabilityManifest, error) {
	return fleet.CapabilityManifest{}, nil
}
func (m *memDirTransport) Exec(context.Context, fleet.Node, fleet.ExecRequest) (fleet.ExecResult, error) {
	return fleet.ExecResult{}, nil
}
func (m *memDirTransport) EnsureEnv(context.Context, fleet.Node, string) (fleet.EnvEnsureResult, error) {
	return fleet.EnvEnsureResult{}, nil
}
func (m *memDirTransport) GetSyncManifest(_ context.Context, _ fleet.Node, wsID string) (fleet.SyncManifest, error) {
	for _, s := range BuiltinSources {
		if s.WorkspaceID() == wsID {
			return ScanSourceDir(s, m.dirs[wsID])
		}
	}
	return fleetsync.Scan(m.dirs[wsID], wsID, fleetsync.Options{})
}
func (m *memDirTransport) PushArchive(_ context.Context, _ fleet.Node, wsID string, tarGz []byte, _ []string) error {
	return fleetsync.UnpackTarGzWithOptions(m.dirs[wsID], tarGz, nil, fleetsync.UnpackOptions{SafeSQLite: true})
}
func (m *memDirTransport) PullArchive(_ context.Context, _ fleet.Node, wsID string, paths []string) ([]byte, error) {
	return fleetsync.PackTarGzWithOptions(m.dirs[wsID], paths, fleetsync.PackOptions{SafeSQLite: true})
}

func TestThreeWayConvergenceAndJSONLUnionMerge(t *testing.T) {
	macClaude := t.TempDir()
	trycooClaude := t.TempDir()
	piClaude := t.TempDir()

	macHist := t.TempDir()
	trycooHist := t.TempDir()
	piHist := t.TempDir()

	// Each of the 3 hosts independently has its own conversation AND its own history.jsonl line!
	writeF := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeF(filepath.Join(macClaude, "sess-mac.jsonl"), `{"msg":"from-mac"}`+"\n")
	writeF(filepath.Join(trycooClaude, "sess-trycoo.jsonl"), `{"msg":"from-trycoo"}`+"\n")
	writeF(filepath.Join(piClaude, "sess-pi.jsonl"), `{"msg":"from-pi"}`+"\n")

	writeF(filepath.Join(macHist, "history.jsonl"), `{"prompt":"mac prompt"}`+"\n")
	writeF(filepath.Join(trycooHist, "history.jsonl"), `{"prompt":"trycoo prompt"}`+"\n")
	writeF(filepath.Join(piHist, "history.jsonl"), `{"prompt":"pi prompt"}`+"\n")

	trTrycoo := &memDirTransport{name: "lan", dirs: map[string]string{
		"transcript:claude":         trycooClaude,
		"transcript:claude-history": trycooHist,
	}}
	trPi := &memDirTransport{name: "lan", dirs: map[string]string{
		"transcript:claude":         piClaude,
		"transcript:claude-history": piHist,
	}}

	peers := []PeerTarget{
		{Node: fleet.Node{Name: "pi", Transport: "lan", Online: true}, Transport: trPi},
		{Node: fleet.Node{Name: "trycoo", Transport: "lan", Online: true}, Transport: trTrycoo},
	}
	sources, err := ResolveSources([]string{"claude"})
	if err != nil {
		t.Fatal(err)
	}

	localDirs := map[string]string{
		"claude":         macClaude,
		"claude-history": macHist,
	}

	// Single 3-way sync pass must converge ALL THREE hosts!
	results := SyncAllPeersWithDirFunc(context.Background(), peers, sources, false, func(s Source) (string, error) {
		return localDirs[s.ID], nil
	})
	for _, pr := range results {
		for _, sr := range pr.Sources {
			if sr.Error != "" {
				t.Fatalf("peer %s source %s error: %s", pr.PeerName, sr.SourceID, sr.Error)
			}
		}
	}

	// Verify ALL 3 hosts now have all 3 session files!
	for name, dir := range map[string]string{"mac": macClaude, "trycoo": trycooClaude, "pi": piClaude} {
		for _, f := range []string{"sess-mac.jsonl", "sess-trycoo.jsonl", "sess-pi.jsonl"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				t.Errorf("%s missing %s after single 3-way sync: %v", name, f, err)
			}
		}
	}

	// Verify ALL 3 hosts have the line-merged union of all 3 history.jsonl entries!
	for name, dir := range map[string]string{"mac": macHist, "trycoo": trycooHist, "pi": piHist} {
		data, err := os.ReadFile(filepath.Join(dir, "history.jsonl"))
		if err != nil {
			t.Fatalf("%s missing history.jsonl: %v", name, err)
		}
		txt := string(data)
		for _, want := range []string{"mac prompt", "trycoo prompt", "pi prompt"} {
			if !strings.Contains(txt, want) {
				t.Errorf("%s history.jsonl missing %q; got:\n%s", name, want, txt)
			}
		}
	}
}

type failingTransport struct {
	memDirTransport
	failManifest bool
}

func (f *failingTransport) GetSyncManifest(ctx context.Context, n fleet.Node, wsID string) (fleet.SyncManifest, error) {
	if f.failManifest {
		return fleet.SyncManifest{}, os.ErrPermission
	}
	return f.memDirTransport.GetSyncManifest(ctx, n, wsID)
}

func TestDryRunVirtualUnionPartialFailureAndJSONLIdempotency(t *testing.T) {
	t.Run("3-way dry-run computes virtual union without writing", func(t *testing.T) {
		dLocal := t.TempDir()
		dA := t.TempDir()
		dB := t.TempDir()
		if err := os.WriteFile(filepath.Join(dLocal, "local.jsonl"), []byte("l\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dA, "from-a.jsonl"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dB, "from-b.jsonl"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		peers := []PeerTarget{
			{Node: fleet.Node{Name: "a", Online: true}, Transport: &memDirTransport{name: "lan", dirs: map[string]string{"transcript:claude": dA}}},
			{Node: fleet.Node{Name: "b", Online: true}, Transport: &memDirTransport{name: "lan", dirs: map[string]string{"transcript:claude": dB}}},
		}
		srcs, _ := ResolveSources([]string{"claude"})
		// Only test the "claude" dir source.
		srcs = []Source{srcs[0]}

		res := SyncAllPeersWithDirFunc(context.Background(), peers, srcs, true, func(Source) (string, error) { return dLocal, nil })
		// Peer A should plan to receive both local.jsonl and from-b.jsonl via virtualUnion.
		if len(res[0].Sources[0].Pushed) != 2 || len(res[1].Sources[0].Pushed) != 2 {
			t.Fatalf("unexpected dry-run virtualUnion plan: a=%+v b=%+v", res[0].Sources[0], res[1].Sources[0])
		}
		// Zero disk writes occurred.
		if _, err := os.Stat(filepath.Join(dLocal, "from-a.jsonl")); err == nil {
			t.Fatalf("dry-run mutated local dir")
		}
	})

	t.Run("partial peer failure still converges healthy peer", func(t *testing.T) {
		dLocal := t.TempDir()
		dHealthy := t.TempDir()
		if err := os.WriteFile(filepath.Join(dHealthy, "ok.jsonl"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		peers := []PeerTarget{
			{Node: fleet.Node{Name: "broken", Online: true}, Transport: &failingTransport{failManifest: true}},
			{Node: fleet.Node{Name: "healthy", Online: true}, Transport: &memDirTransport{name: "lan", dirs: map[string]string{"transcript:claude": dHealthy}}},
		}
		srcs, _ := ResolveSources([]string{"claude"})
		srcs = []Source{srcs[0]}

		res := SyncAllPeersWithDirFunc(context.Background(), peers, srcs, false, func(Source) (string, error) { return dLocal, nil })
		if res[0].Sources[0].Error == "" {
			t.Errorf("expected error on broken peer")
		}
		if res[1].Sources[0].Error != "" {
			t.Errorf("healthy peer failed: %s", res[1].Sources[0].Error)
		}
		if _, err := os.Stat(filepath.Join(dLocal, "ok.jsonl")); err != nil {
			t.Errorf("healthy peer file not pulled: %v", err)
		}
	})

	t.Run("chunkBySize splits batches and MergeJSONLLines is idempotent", func(t *testing.T) {
		batches := chunkBySize([]string{"a", "b", "c"}, map[string]int64{"a": 6, "b": 6, "c": 4}, 10)
		if len(batches) != 2 {
			t.Fatalf("chunkBySize = %v, want 2 batches", batches)
		}
		base := []byte("{\"a\":1}\n\n{\"b\":2}\n")
		merged, changed, err := MergeJSONLLines(base, []byte("{\"a\":1}\n"))
		if err != nil || changed || string(merged) != string(base) {
			t.Fatalf("expected idempotent no-op merge, got changed=%v err=%v", changed, err)
		}
	})
}

func TestSQLiteWALHardeningEndToEnd(t *testing.T) {
	dHub := t.TempDir()
	dMac := t.TempDir()

	writeF := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Hub has an older closed copy of live.db; Mac currently has live.db open with WAL/SHM and a .bak.
	writeF(filepath.Join(dHub, "live.db"), "older-hub-copy")
	writeF(filepath.Join(dMac, "live.db"), "active-mac-db")
	writeF(filepath.Join(dMac, "live.db-wal"), "active-mac-wal")
	writeF(filepath.Join(dMac, "live.db-shm"), "active-mac-shm")
	writeF(filepath.Join(dMac, "live.db.bak"), "backup-do-not-sync")
	// Closed DB on Mac should still sync cleanly to Hub.
	writeF(filepath.Join(dMac, "closed.db"), "clean-closed-db")

	srcs, err := ResolveSources([]string{"antigravity-conversations"})
	if err != nil || len(srcs) != 1 {
		t.Fatalf("ResolveSources: %v", err)
	}
	peers := []PeerTarget{
		{
			Node:      fleet.Node{Name: "byk-mac", Online: true},
			Transport: &memDirTransport{name: "lan", dirs: map[string]string{"transcript:antigravity-conversations": dMac}},
		},
	}

	res := SyncAllPeersWithDirFunc(context.Background(), peers, srcs, false, func(Source) (string, error) { return dHub, nil })
	if res[0].Sources[0].Error != "" {
		t.Fatalf("sync error: %s", res[0].Sources[0].Error)
	}

	// 1. closed.db synced cleanly to Hub.
	if got, err := os.ReadFile(filepath.Join(dHub, "closed.db")); err != nil || string(got) != "clean-closed-db" {
		t.Fatalf("closed.db on hub = %q, %v", got, err)
	}
	// 2. Mac's active live.db was NOT overwritten by Hub's older copy, nor pushed in torn state to Hub.
	if got, err := os.ReadFile(filepath.Join(dMac, "live.db")); err != nil || string(got) != "active-mac-db" {
		t.Fatalf("live.db on mac was corrupted/overwritten: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dHub, "live.db")); err != nil || string(got) != "older-hub-copy" {
		t.Fatalf("live.db on hub should remain untouched while mac is locked: %q, %v", got, err)
	}
	// 3. Sidecar and .bak files never synced to Hub.
	for _, forbidden := range []string{"live.db-wal", "live.db-shm", "live.db.bak"} {
		if _, err := os.Stat(filepath.Join(dHub, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("forbidden file %q appeared on hub", forbidden)
		}
	}
}
