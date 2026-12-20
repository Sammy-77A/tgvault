package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// watchRig backs up a library with one movie (two files) and one show
// (two episodes in one season), all on disk.
func watchRig(t *testing.T) (*Engine, string) {
	t.Helper()
	e, st, _, root, dir := moveRig(t)
	st.Set(SettingMediaRoot, "R/tgmoviebox")
	lib := filepath.Join(dir, "tgmoviebox")
	write(t, filepath.Join(lib, "Movies", "Up (2009)", "Up (2009).mkv"), "up")
	write(t, filepath.Join(lib, "Movies", "Up (2009)", "Up (2009).extras.mkv"), "upx")
	write(t, filepath.Join(lib, "Shows", "Futurama (1999)", "Season 01", "Futurama - S01E01.mkv"), "e1")
	write(t, filepath.Join(lib, "Shows", "Futurama (1999)", "Season 01", "Futurama - S01E02.mkv"), "e2")
	syncAll(t, e, st, root)
	return e, lib
}

func findTitle(ts []LibTitle, title string) *LibTitle {
	for i := range ts {
		if ts[i].Title == title {
			return &ts[i]
		}
	}
	return nil
}

func findFile(t *LibTitle, name string) *LibFile {
	for i := range t.Files {
		if t.Files[i].Name == name {
			return &t.Files[i]
		}
	}
	return nil
}

func TestWatchTitlesOnlyLocalOnesCarryDisk(t *testing.T) {
	e, lib := watchRig(t)
	ts, err := e.WatchTitles()
	if err != nil {
		t.Fatal(err)
	}
	up := findTitle(ts, "Up")
	if up == nil || len(up.Files) != 2 {
		t.Fatalf("setup: %+v", up)
	}
	if up.LocalSize != up.Size || up.Files[0].Disk == "" {
		t.Errorf("Up should be wholly on this PC: localSize=%d size=%d disk=%q", up.LocalSize, up.Size, up.Files[0].Disk)
	}
	if up.State != "" {
		t.Errorf("nothing watched yet, state is %q", up.State)
	}

	// a file deleted from disk is no longer here, but its title stays listed
	if err := os.Remove(filepath.Join(lib, "Movies", "Up (2009)", "Up (2009).extras.mkv")); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	up = findTitle(ts, "Up")
	if up == nil || len(up.Files) != 2 {
		t.Fatalf("the cloud copy keeps the title listed: %+v", up)
	}
	var onDisk int64
	for _, f := range up.Files {
		if f.Disk != "" {
			onDisk += f.Size
		}
	}
	if onDisk != up.LocalSize || onDisk == up.Size {
		t.Errorf("LocalSize should count only what is here: %d vs %d (size %d)", onDisk, up.LocalSize, up.Size)
	}
}

func TestWatchProgressSavesAndMarksSeen(t *testing.T) {
	e, _ := watchRig(t)
	p := e.MediaRoot() + "/Movies/Up (2009)/Up (2009).mkv"

	// halfway: saved, not watched, title becomes watching
	if err := e.WatchProgress(p, 30_000, 60_000); err != nil {
		t.Fatal(err)
	}
	ts, _ := e.WatchTitles()
	up := findTitle(ts, "Up")
	if up.State != "watching" {
		t.Errorf("state %q, want watching", up.State)
	}
	f := findFile(up, "Up (2009).mkv")
	if f.Pos != 30_000 || f.Dur != 60_000 || f.Watched {
		t.Errorf("progress not saved: %+v", f)
	}

	// near the end: counts as watched
	if err := e.WatchProgress(p, 58_000, 60_000); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	up = findTitle(ts, "Up")
	f = findFile(up, "Up (2009).mkv")
	if !f.Watched || f.Pos != 60_000 {
		t.Errorf("96%% should be watched at full length: %+v", f)
	}

	// a tiny position (just opened) isn't progress
	if err := e.WatchProgress(p, 2_000, 60_000); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	if !findFile(findTitle(ts, "Up"), "Up (2009).mkv").Watched {
		t.Error("watched must stay once reached")
	}
}

func TestWatchShowEpisodesSeparately(t *testing.T) {
	e, _ := watchRig(t)
	e1 := e.MediaRoot() + "/Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv"
	if err := e.WatchProgress(e1, 500, 1_500); err != nil {
		t.Fatal(err)
	}
	ts, _ := e.WatchTitles()
	sh := findTitle(ts, "Futurama")
	if sh == nil || len(sh.Seasons) != 1 || len(sh.Seasons[0].Episodes) != 2 {
		t.Fatalf("setup: %+v", sh)
	}
	if sh.Seasons[0].Episodes[0].Pos != 500 {
		t.Errorf("E01 progress: %+v", sh.Seasons[0].Episodes[0])
	}
	if sh.Seasons[0].Episodes[1].Pos != 0 {
		t.Errorf("E02 has no progress: %+v", sh.Seasons[0].Episodes[1])
	}
}

func TestWatchMarkDoneAndForget(t *testing.T) {
	e, _ := watchRig(t)
	p := e.MediaRoot() + "/Movies/Up (2009)/Up (2009).mkv"
	folder := e.MediaRoot() + "/Movies/Up (2009)"

	if err := e.WatchMarkDone(e.MediaRoot() + "/Documents/Nope"); err == nil {
		t.Error("a folder outside Movies/Shows shapes must be refused")
	}
	if err := e.WatchProgress(p, 1000, 60_000); err != nil {
		t.Fatal(err)
	}
	if err := e.WatchMarkDone(folder); err != nil {
		t.Fatal(err)
	}
	ts, _ := e.WatchTitles()
	if got := findTitle(ts, "Up").State; got != "done" {
		t.Errorf("state %q, want done", got)
	}
	// watching again after done doesn't flip the state back
	if err := e.WatchProgress(p, 2000, 60_000); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	if got := findTitle(ts, "Up").State; got != "done" {
		t.Errorf("done must stay done, got %q", got)
	}
	if err := e.WatchForget(folder); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	if got := findTitle(ts, "Up").State; got != "" {
		t.Errorf("forget should clear the state, got %q", got)
	}
}

func TestWatchProgressRejectsOutsideLibrary(t *testing.T) {
	e, _ := watchRig(t)
	if err := e.WatchProgress("R/Documents/notes.txt", 100, 1000); err == nil {
		t.Error("a file outside the library must be refused")
	}
	if err := e.WatchProgress(e.MediaRoot()+"/Movies/Up (2009)/Up (2009).mkv", -1, 1000); err == nil {
		t.Error("a negative position must be refused")
	}
}

func TestWatchMarkSeasonDone(t *testing.T) {
	e, _ := watchRig(t)
	folder := e.MediaRoot() + "/Shows/Futurama (1999)"
	e1 := folder + "/Season 01/Futurama - S01E01.mkv"
	if err := e.WatchProgress(e1, 500, 1_500); err != nil {
		t.Fatal(err)
	}
	if err := e.WatchMarkSeasonDone(folder, 1); err != nil {
		t.Fatal(err)
	}
	ts, _ := e.WatchTitles()
	sh := findTitle(ts, "Futurama")
	if sh.State != "watching" {
		t.Errorf("show state %q, want watching", sh.State)
	}
	if sh.Seasons[0].State != "done" {
		t.Errorf("season state %q, want done", sh.Seasons[0].State)
	}
	// forgetting the show hides the season state too
	if err := e.WatchForget(folder); err != nil {
		t.Fatal(err)
	}
	ts, _ = e.WatchTitles()
	sh = findTitle(ts, "Futurama")
	if sh.State != "" || sh.Seasons[0].State != "" {
		t.Errorf("forget should clear show and season states: %q %q", sh.State, sh.Seasons[0].State)
	}
	// a bad season is refused
	if err := e.WatchMarkSeasonDone(folder, -1); err == nil {
		t.Error("a negative season must be refused")
	}
}
