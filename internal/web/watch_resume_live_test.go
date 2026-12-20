package web

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/store"
)

// watchResumeRig is a library with the test video as one movie and as two
// episodes of one show, all on disk and safely backed up.
func watchResumeRig(t *testing.T, video []byte) (*Server, *backup.Engine, string) {
	t.Helper()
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
	libDir := filepath.Join(dir, "lib")
	files := map[int]string{
		1: "Movies/Test Movie (2020)/Test Movie (2020).mp4",
		2: "Shows/Test Show (2020)/Season 01/Test Show - S01E01.mp4",
		3: "Shows/Test Show (2020)/Season 01/Test Show - S01E02.mp4",
	}
	for id, rel := range files {
		p := filepath.Join(libDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, video, 0o644); err != nil {
			t.Fatal(err)
		}
		cloud := "R/lib/" + rel
		if err := st.UpsertSeen(store.Item{CloudPath: cloud, RootID: root.ID, Rel: rel,
			Kind: store.KindFile, Size: int64(len(video)), Mtime: time.Now().Unix(), State: store.StateSynced}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddVersion(store.Version{MsgID: id, CloudPath: cloud, Kind: store.KindFile,
			Size: int64(len(video)), Hash: "h", UploadedAt: time.Now().Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{st: st, eng: eng, addr: "127.0.0.1:1"}, eng, libDir
}

func killPID(t *testing.T, pid int) {
	t.Helper()
	_ = exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid)).Run()
	time.Sleep(time.Second)
}

// Watch, stop partway, Watch again: VLC must open at the saved point. The
// saved position of the first polls proves it: resumed at 6 s, the first
// reading is around 6 s; without the resume it would be near 0. The same is
// checked for an episode in the middle of a show. Needs VLC and
// TGVAULT_TEST_VIDEO (a video of at least a couple of minutes); a VLC window
// opens for a few seconds each phase.
func TestLiveVLCResumesAtTheSavedPoint(t *testing.T) {
	exe := vlcPath()
	if exe == "" {
		t.Skip("VLC isn't installed")
	}
	src := os.Getenv("TGVAULT_TEST_VIDEO")
	if src == "" {
		t.Skip("TGVAULT_TEST_VIDEO not set")
	}
	video, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	s, eng, _ := watchResumeRig(t, video)

	// Watch a movie partway (75% into a pretend 10-minute film), stop, Watch again
	movie := "R/lib/Movies/Test Movie (2020)/Test Movie (2020).mp4"
	if err := eng.WatchProgress(movie, 450_000, 600_000); err != nil {
		t.Fatal(err)
	}
	var open struct {
		Pid int `json:"pid"`
	}
	if code := post(t, s.watchOpen, "/api/watch/open",
		`{"folder":"R/lib/Movies/Test Movie (2020)"}`, &open); code != 200 {
		t.Fatalf("open: %d", code)
	}
	defer killPID(t, open.Pid)
	deadline := time.Now().Add(45 * time.Second)
	first := int64(0)
	for time.Now().Before(deadline) {
		ts, _ := eng.WatchTitles()
		if p := ts[0].Files[0].Pos; p > 0 {
			first = p
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if first == 0 {
		t.Fatal("nothing was saved while VLC played")
	}
	t.Logf("movie's first saved position: %d ms (resume point 450000)", first)
	if first < 400_000 {
		t.Errorf("VLC did not resume: first reading %d ms, wanted around 450000", first)
	}
	killPID(t, open.Pid)

	// the same for an episode in the middle of a show
	e1 := "R/lib/Shows/Test Show (2020)/Season 01/Test Show - S01E01.mp4"
	if err := eng.WatchProgress(e1, 450_000, 600_000); err != nil {
		t.Fatal(err)
	}
	if code := post(t, s.watchOpen, "/api/watch/open",
		`{"folder":"R/lib/Shows/Test Show (2020)"}`, &open); code != 200 {
		t.Fatalf("open the show: %d", code)
	}
	deadline = time.Now().Add(45 * time.Second)
	first = 0
	var opened string
	for time.Now().Before(deadline) {
		ts, _ := eng.WatchTitles()
		sh := ts[0]
		if sh.Title != "Test Show" {
			sh = ts[1]
		}
		for _, sn := range sh.Seasons {
			for _, f := range sn.Episodes {
				if f.Pos > 0 && opened == "" {
					opened, first = f.Name, f.Pos
				}
			}
		}
		if opened != "" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if opened == "" {
		t.Fatal("nothing was saved while VLC played the episode")
	}
	if opened != "Test Show - S01E01.mp4" {
		t.Errorf("the wrong episode opened: %q", opened)
	}
	t.Logf("episode's first saved position: %d ms (resume point 450000)", first)
	if first < 400_000 {
		t.Errorf("VLC did not resume the episode: first reading %d ms", first)
	}
	killPID(t, open.Pid)
	_ = fmt.Sprint()
}
