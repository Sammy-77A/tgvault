package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/store"
	"github.com/Sammy-77A/tgvault/internal/tgclient"
)

// The Watched tab's visual check: a server over seeded temporary data that
// stays up while TGVAULT_UI_SERVE gives a port, so the page can be looked at
// with a real browser. Skipped without the variable (so CI skips it):
//
//	TGVAULT_UI_SERVE=8899 go test ./internal/web -run TestUIServe -v
//
// Open http://127.0.0.1:<port>/?t=testtoken — delete the file
// <dataDir>/keep to end it.
func TestUIServe(t *testing.T) {
	port := os.Getenv("TGVAULT_UI_SERVE")
	if port == "" {
		t.Skip("TGVAULT_UI_SERVE not set")
	}
	dir := t.TempDir()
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
	if err := st.Set(backup.SettingTMDBKey, "k"); err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(dir, "lib")
	// one in-progress show, one show split over two folders, one done movie,
	// one not-started movie, one cloud-only movie
	type seed struct {
		rel     string
		msg     int
		watched bool
		pos     int64
	}
	seeds := []struct {
		kind   string
		norm   string
		tmdb   int
		poster string
		files  []seed
	}{
		{"show", "shameless", 34307, "/sh.jpg", []seed{
			{"Shows/Shameless (2011)/Season 01/Shameless - S01E01.mkv", 11, true, 0},
			{"Shows/Shameless (2011)/Season 01/Shameless - S01E02.mkv", 12, true, 0},
			{"Shows/Shameless (2011)/Season 01/Shameless - S01E03.mkv", 13, false, 1_800_000},
			{"Shows/Shameless (2011)/Season 05/Shameless - S05E14.mkv", 14, false, 0},
			{"Shows/Shameless (2011)/Season 05/Shameless - S05E15.mkv", 15, false, 0},
			{"Shows/Shameless (2011)/Season 05/Shameless - S05E16.mkv", 16, false, 464_000},
		}},
		{"show", "archer", 34307, "/sh.jpg", []seed{
			{"Shows/Archer (2009)/Season 05/Archer - S05E07.mkv", 21, false, 0},
			{"Shows/Archer (2009)/Season 05/Archer - S05E08.mkv", 22, false, 0},
			{"Shows/Archer/Season 01/Archer - S01E01.mkv", 23, true, 0},
		}},
		{"movie", "the matrix", 603, "/mx.jpg", []seed{
			{"Movies/The Matrix (1999)/The Matrix (1999).mkv", 31, true, 0},
		}},
		{"movie", "up", 14160, "/up.jpg", []seed{
			{"Movies/Up (2009)/Up (2009).mkv", 32, false, 0},
		}},
		{"movie", "heat", 0, "", []seed{
			{"Movies/Heat (1995)/Heat (1995).mkv", 33, false, 0},
		}},
	}
	now := time.Now().Unix()
	for _, sd := range seeds {
		for _, f := range sd.files {
			p := filepath.Join(libDir, filepath.FromSlash(f.rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("data "+f.rel), 0o644); err != nil {
				t.Fatal(err)
			}
			cloud := "R/lib/" + f.rel
			if err := st.UpsertSeen(store.Item{CloudPath: cloud, RootID: root.ID, Rel: f.rel,
				Kind: store.KindFile, Size: int64(len(f.rel) + 5), Mtime: now, State: store.StateSynced}); err != nil {
				t.Fatal(err)
			}
			if err := st.AddVersion(store.Version{MsgID: f.msg, CloudPath: cloud, Kind: store.KindFile,
				Size: int64(len(f.rel) + 5), Hash: "h", UploadedAt: now - int64(9-f.msg)*86400}); err != nil {
				t.Fatal(err)
			}
			if f.watched {
				if err := st.Set("watch.seen:"+cloud, "1"); err != nil {
					t.Fatal(err)
				}
			}
			if f.pos > 0 {
				if err := st.Set("watch.pos:"+cloud, fmt.Sprintf("%d/%d", f.pos, 2_966_000)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// Heat is only in the backup: its local copy is gone
	if err := os.Remove(filepath.Join(libDir, "Movies", "Heat (1995)", "Heat (1995).mkv")); err != nil {
		t.Fatal(err)
	}
	// real playable clips, when the caller made them with ffmpeg (see the
	// probe below the tab): one direct-play movie, one show with a direct,
	// a transcoded and an audio-only-transcoded episode
	clips := os.Getenv("TGVAULT_CLIPS")
	if clips != "" {
		msgID := 40
		copy := func(src, rel string) {
			msgID++
			p := filepath.Join(libDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
			cloud := "R/lib/" + rel
			if err := st.UpsertSeen(store.Item{CloudPath: cloud, RootID: root.ID, Rel: rel,
				Kind: store.KindFile, Size: int64(len(b)), Mtime: now, State: store.StateSynced}); err != nil {
				t.Fatal(err)
			}
			if err := st.AddVersion(store.Version{MsgID: msgID, CloudPath: cloud,
				Kind: store.KindFile, Size: int64(len(b)), Hash: "h", UploadedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		copy(filepath.Join(clips, "h264_aac.mp4"), "Movies/Pocket Film (2024)/Pocket Film (2024).mp4")
		copy(filepath.Join(clips, "h264_aac.mp4"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E01.mp4")
		copy(filepath.Join(clips, "hevc_aac.mkv"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E02.mkv")
		copy(filepath.Join(clips, "h264_ac3.mkv"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E03.mkv")
		if _, err := os.Stat(filepath.Join(clips, "hevc10.mkv")); err == nil {
			copy(filepath.Join(clips, "hevc10.mkv"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E04.mkv")
			copy(filepath.Join(clips, "long60.mkv"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E05.mkv")
			copy(filepath.Join(clips, "hevc90.mkv"), "Shows/Probe Show (2024)/Season 01/Probe Show - S01E06.mkv")
		}
		tools := filepath.Join(dir, "tools")
		if err := os.MkdirAll(tools, 0o755); err != nil {
			t.Fatal(err)
		}
		ffb, err := os.ReadFile(filepath.Join(os.Getenv("APPDATA"), "tgvault", "tools", "ffmpeg.exe"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tools, "ffmpeg.exe"), ffb, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// remembered TMDB matches for every title that has one
	meta := map[string]libMeta{
		"show|shameless|2011":   {34307, "/sh.jpg"},
		"show|archer|2009":      {34307, "/sh.jpg"},
		"movie|the matrix|1999": {603, "/mx.jpg"},
		"movie|up|2009":         {14160, "/up.jpg"},
	}
	b, _ := json.Marshal(meta)
	if err := st.Set("mb.meta", string(b)); err != nil {
		t.Fatal(err)
	}
	// states: Shameless watching, Archer watching, The Matrix done
	for key, v := range map[string]string{
		"watch.state:show|shameless":   "watching",
		"watch.state:show|archer":      "watching",
		"watch.state:movie|the matrix": "done",
	} {
		if err := st.Set(key, v); err != nil {
			t.Fatal(err)
		}
	}

	// open the app the way a logged-in device that is reconnecting opens:
	// API keys stored, a session file present, and the account remembered
	if err := st.Set("api_id", "1"); err != nil {
		t.Fatal(err)
	}
	if err := st.Set("api_hash", "h"); err != nil {
		t.Fatal(err)
	}
	if err := st.Set("tg_account", "Test Account"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := fakeTMDB(t)
	s := &Server{st: st, eng: eng, tg: tgclient.New(st, dir, "test"),
		addr: "127.0.0.1:" + port, token: "testtoken", version: "test",
		tmdbBase: fake.URL, imageBase: fake.URL + "/t/p", mux: http.NewServeMux()}
	s.routes()
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Serve(ctx, l) }()
	t.Logf("serving the seeded Watched tab at http://127.0.0.1:%s/?t=testtoken", port)

	marker := filepath.Join(dir, "keep")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err != nil {
			return // the marker was removed: done looking
		}
		time.Sleep(time.Second)
	}
}
