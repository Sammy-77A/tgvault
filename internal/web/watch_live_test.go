package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/store"
)

// Plays a real video in real VLC through the Watched tab's own launcher and
// checks the poller saves where playback got to. Needs VLC installed and a
// small video to play, given as TGVAULT_TEST_VIDEO; without either the test
// skips (so CI and other machines skip it):
//
//	TGVAULT_TEST_VIDEO=C:\path\to\small.mp4 go test -run LiveVLC ./internal/web
//
// A VLC window opens for a few seconds while it runs.
func TestLiveVLCWatch(t *testing.T) {
	exe := vlcPath()
	if exe == "" {
		t.Skip("VLC isn't installed")
	}
	src := os.Getenv("TGVAULT_TEST_VIDEO")
	if src == "" {
		t.Skip("TGVAULT_TEST_VIDEO not set")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("TGVAULT_TEST_VIDEO: %v", err)
	}

	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib", "Movies", "Test Movie (2020)")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(libDir, "Test Movie (2020).mp4")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, b, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := backup.NewWith(st, &mailTG{}, dir)
	root, err := st.AddRoot(filepath.Join(dir, "lib"), "R")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(backup.SettingMediaRoot, "R/lib"); err != nil {
		t.Fatal(err)
	}
	rel := "Movies/Test Movie (2020)/Test Movie (2020).mp4"
	cloud := "R/lib/" + rel
	if err := st.UpsertSeen(store.Item{CloudPath: cloud, RootID: root.ID, Rel: rel,
		Kind: store.KindFile, Size: int64(len(b)), Mtime: time.Now().Unix(), State: store.StateSynced}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddVersion(store.Version{MsgID: 1, CloudPath: cloud, Kind: store.KindFile,
		Size: int64(len(b)), Hash: "h", UploadedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}

	s := &Server{st: st, eng: eng, addr: "127.0.0.1:1"}
	titles, err := eng.WatchTitles()
	if err != nil {
		t.Fatal(err)
	}
	if len(titles) != 1 || titles[0].LocalSize == 0 {
		t.Fatalf("setup: the title isn't on this PC: %+v", titles)
	}
	title := titles[0]

	sess, err := startVLC(exe, []string{title.Files[0].Disk}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.cmd.Process.Kill() })
	done := make(chan struct{})
	go func() { _ = sess.cmd.Wait(); close(done) }()
	go s.followThisVLC(sess.port, sess.pw, tracksOf(title), done)

	// within a few seconds the poller must have saved a position and a length
	// (the Watched tab keeps its own keys; eng.Progress is the phone's)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ts, _ := eng.WatchTitles()
		if f := ts[0].Files[0]; f.Dur > 0 {
			t.Logf("progress saved: %d/%d ms", f.Pos, f.Dur)
			if ts[0].State != "watching" {
				t.Errorf("state %q, want watching", ts[0].State)
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("no progress was saved while VLC played the file")
}
