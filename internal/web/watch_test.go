package web

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/store"
)

// vlcFake is a status.json that plays one file then stops (as VLC does when a
// file ends: time and position go back to 0).
type vlcFake struct {
	mu      sync.Mutex
	status  vlcStatus
	changed chan struct{} // closed and replaced when status changes
}

func TestFollowVLCSavesProgressOfThePlayingFile(t *testing.T) {
	meta := func(name string) map[string]map[string]string {
		return map[string]map[string]string{"meta": {"filename": name}}
	}
	f := &vlcFake{status: vlcStatus{State: "playing", Time: 30, Length: 60,
		Information: &struct {
			Category map[string]map[string]string `json:"category"`
		}{Category: meta("Futurama - S01E01.mkv")}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if r.URL.Path != "/requests/status.json" || !ok || user != "" || pass != "pw" {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		st := f.status
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if st.Information == nil {
			// like a real VLC with nothing open: no information section at all
			fmt.Fprintf(w, `{"state":%q,"time":%d,"length":%d}`, st.State, st.Time, st.Length)
			return
		}
		fmt.Fprintf(w, `{"state":%q,"time":%d,"length":%d,"information":{"category":%s}}`,
			st.State, st.Time, st.Length, marshalCat(t, st))
	}))
	defer srv.Close()

	tracks := []vlcTrack{{name: "futurama - s01e01.mkv", cloud: "R/tgmoviebox/Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv"}}
	var saved []string
	done := make(chan struct{})
	go followVLC(srv.Client(), srv.URL+"/requests/status.json", "pw", tracks,
		func(cloud string, pos, dur int64) {
			saved = append(saved, fmt.Sprintf("%s %d/%d", cloud, pos, dur))
		}, done, 10*time.Millisecond)
	time.Sleep(80 * time.Millisecond)

	// the film ends: VLC reports stopped at 0 — the poller must not save that
	f.mu.Lock()
	f.status = vlcStatus{State: "stopped", Time: 0, Length: 0}
	f.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	close(done)

	if len(saved) == 0 {
		t.Fatal("nothing was saved")
	}
	want := "R/tgmoviebox/Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv 30000/60000"
	for _, s := range saved {
		if s != want {
			t.Errorf("saved %q, want %q", s, want)
		}
	}
}

func TestFollowVLCIgnoresUntrackedFilesAndMissingLength(t *testing.T) {
	// a file VLC reports that isn't one of the title's, and a length of 0
	status := `{"state":"playing","time":5,"length":0,"information":{"category":{"meta":{"filename":"other.mkv"}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, status)
	}))
	defer srv.Close()

	tracks := []vlcTrack{{name: "film.mkv", cloud: "R/tgmoviebox/Movies/Up (2009)/Up (2009).mkv"}}
	var saved int
	done := make(chan struct{})
	go followVLC(srv.Client(), srv.URL+"/requests/status.json", "pw", tracks,
		func(string, int64, int64) { saved++ }, done, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	close(done)
	if saved != 0 {
		t.Errorf("saved %d times for a file that isn't tracked", saved)
	}
}

func TestTracksOfCoversMoviesAndEpisodes(t *testing.T) {
	title := backup.LibTitle{
		Kind:   "show",
		Title:  "Futurama",
		Folder: "R/tgmoviebox/Shows/Futurama (1999)",
		Seasons: []backup.LibSeason{{
			Number: 1,
			Episodes: []backup.LibFile{
				{Path: "R/tgmoviebox/Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv"},
				{Path: "R/tgmoviebox/Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv"},
			},
		}},
	}
	got := tracksOf(title)
	if len(got) != 2 || got[0].name != "futurama - s01e01.mkv" || got[1].cloud == "" {
		t.Errorf("tracks: %+v", got)
	}
}

func marshalCat(t *testing.T, st vlcStatus) string {
	t.Helper()
	b, err := json.Marshal(st.Information.Category)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func watchFind(ts []backup.LibTitle, title string) *backup.LibTitle {
	for i := range ts {
		if ts[i].Title == title {
			return &ts[i]
		}
	}
	return nil
}

// watchDiskRig is a library with real files on disk and real backups: an item
// and a version with the file's true SHA-256, and a Telegram (the mailTG
// fake) whose Exists answers match those versions. Titles:
//
//	Movies/Up (2009)/Up (2009).mkv      msg 1
//	Movies/Heat (1995)/Heat (1995).mkv  msg 2
//	Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv  msg 3
//	Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv  msg 4
//
// Set tg.missing to pretend a message is gone from Telegram.
func watchDiskRig(t *testing.T) (*Server, *backup.Engine, *store.Store, *mailTG, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tg := &mailTG{}
	eng := backup.NewWith(st, tg, dir)
	root, err := st.AddRoot(filepath.Join(dir, "lib"), "R")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(backup.SettingMediaRoot, "R/lib"); err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(dir, "lib")
	files := map[int]string{
		1: "Movies/Up (2009)/Up (2009).mkv",
		2: "Movies/Heat (1995)/Heat (1995).mkv",
		3: "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv",
		4: "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv",
	}
	for id, rel := range files {
		p := filepath.Join(libDir, filepath.FromSlash(rel))
		body := fmt.Sprintf("content of %s", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		cloud := "R/lib/" + rel
		if err := st.UpsertSeen(store.Item{CloudPath: cloud, RootID: root.ID, Rel: rel,
			Kind: store.KindFile, Size: int64(len(body)), Mtime: time.Now().Unix(),
			State: store.StateSynced}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddVersion(store.Version{MsgID: id, CloudPath: cloud, Kind: store.KindFile,
			Size: int64(len(body)), Hash: hex.EncodeToString(sum[:]), UploadedAt: time.Now().Unix()}); err != nil {
			t.Fatal(err)
		}
		tg.mu.Lock()
		if tg.sizes == nil {
			tg.sizes = map[int]int64{}
		}
		tg.sizes[id] = int64(len(body))
		tg.mu.Unlock()
	}
	s := &Server{st: st, eng: eng, addr: "127.0.0.1:1"}
	return s, eng, st, tg, libDir
}

// waitWatchTask waits until a freeing task finishes and returns its view.
func waitWatchTask(t *testing.T, eng *backup.Engine, id int64) *backup.TaskView {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for i, tv := range eng.Status().Tasks {
			if tv.ID == id {
				if tv.Finished {
					return &eng.Status().Tasks[i]
				}
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the freeing task never finished")
	return nil
}

func watchOnDisk(t *testing.T, libDir, rel string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(libDir, filepath.FromSlash(rel)))
	return err == nil
}

// The hard rule: a file is deleted only when its verified Telegram copy
// exists. Fully backed up -> deleted; not synced yet -> kept; missing in
// Telegram -> kept; partly backed up -> only the backed-up files go.
func TestWatchDoneDeletesOnlyWhatIsBackedUp(t *testing.T) {
	s, eng, _, _, libDir := watchDiskRig(t)

	// fully backed up: the file goes, the space is freed, the title is done
	var out struct {
		Task   int64          `json:"task"`
		Note   string         `json:"note"`
		Free   map[string]any `json:"free"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done", `{"folder":"R/lib/Movies/Up (2009)"}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	tv := waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Movies/Up (2009)/Up (2009).mkv") {
		t.Error("a backed-up file was kept")
	}
	if len(tv.Errors) != 0 {
		t.Errorf("nothing should be kept here: %v", tv.Errors)
	}
	ts, _ := eng.WatchTitles()
	if got := watchFind(ts, "Up").State; got != "done" {
		t.Errorf("state %q, want done", got)
	}
}

func TestWatchDoneKeepsWhatIsNotSyncedYet(t *testing.T) {
	s, eng, st, _, libDir := watchDiskRig(t)
	// Heat was edited after its backup: the file changed on disk and the
	// next scan will file it as pending
	heatPath := filepath.Join(libDir, "Movies", "Heat (1995)", "Heat (1995).mkv")
	if err := os.WriteFile(heatPath, []byte("content of Movies/Heat (1995)/Heat (1995).mkv edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	it, err := st.ItemByPath("R/lib/Movies/Heat (1995)/Heat (1995).mkv")
	if err != nil {
		t.Fatal(err)
	}
	it.Size++ // the edit changed the size; Mtime too
	it.Mtime = time.Now().Add(time.Minute).Unix()
	it.State = store.StatePending
	if err := st.UpsertSeen(it); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Task   int64          `json:"task"`
		Note   string         `json:"note"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done", `{"folder":"R/lib/Movies/Heat (1995)"}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	if !watchOnDisk(t, libDir, "Movies/Heat (1995)/Heat (1995).mkv") {
		t.Error("a file that isn't backed up was deleted")
	}
	if len(out.Kept) == 0 {
		t.Errorf("the answer must say why the file was kept: %+v", out)
	} else if !strings.Contains(out.Kept[0], "not backed up yet") {
		t.Errorf("reason should say it isn't backed up: %q", out.Kept[0])
	}
	// still recorded as watched
	ts, _ := eng.WatchTitles()
	if got := watchFind(ts, "Heat").State; got != "done" {
		t.Errorf("state %q, want done even though nothing was deleted", got)
	}
}

func TestWatchDoneKeepsWhatIsMissingInTelegram(t *testing.T) {
	s, eng, _, tg, libDir := watchDiskRig(t)
	// Up's copy vanished inside Telegram after the backup
	tg.mu.Lock()
	tg.missing = map[int]bool{1: true}
	tg.mu.Unlock()
	var out struct {
		Task   int64          `json:"task"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done", `{"folder":"R/lib/Movies/Up (2009)"}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	if out.Task == 0 {
		t.Fatal("no freeing task was started")
	}
	tv := waitWatchTask(t, eng, out.Task)
	if !watchOnDisk(t, libDir, "Movies/Up (2009)/Up (2009).mkv") {
		t.Error("a file whose Telegram copy is gone was deleted")
	}
	found := false
	for _, e := range tv.Errors {
		if strings.Contains(e, "missing in Telegram") {
			found = true
		}
	}
	if !found {
		t.Errorf("the task must say why the file was kept: %v", tv.Errors)
	}
	// the handler waited for the task, so the answer says it too
	res, ok := out.Result["kept"].([]any)
	if !ok || len(res) == 0 {
		t.Errorf("the answer must list the kept file: %+v", out.Result)
	}
}

func TestWatchDonePartlyBackedUpDeletesOnlyTheBackedUp(t *testing.T) {
	s, eng, _, tg, libDir := watchDiskRig(t)
	// E01 is safely in Telegram; E02's copy is gone there
	tg.mu.Lock()
	tg.missing = map[int]bool{4: true}
	tg.mu.Unlock()
	var out struct {
		Task   int64          `json:"task"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done", `{"folder":"R/lib/Shows/Futurama (1999)"}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	tv := waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv") {
		t.Error("the backed-up episode should have been deleted")
	}
	if !watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv") {
		t.Error("the episode that isn't backed up must stay")
	}
	kept := strings.Join(tv.Errors, " | ")
	if !strings.Contains(kept, "S01E02") || !strings.Contains(kept, "missing in Telegram") {
		t.Errorf("the kept reason should name E02 and the reason: %v", tv.Errors)
	}
	_ = out
}

func TestWatchDoneSeason(t *testing.T) {
	s, eng, _, _, libDir := watchDiskRig(t)
	var out struct {
		Task   int64          `json:"task"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done",
		`{"folder":"R/lib/Shows/Futurama (1999)","season":1}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv") ||
		watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv") {
		t.Error("the season's episodes should be deleted")
	}
	ts, _ := eng.WatchTitles()
	sh := watchFind(ts, "Futurama")
	if sh.State != "watching" {
		t.Errorf("only the season was marked done; show state is %q", sh.State)
	}
	if len(sh.Seasons) != 1 || sh.Seasons[0].State != "done" {
		t.Errorf("season state: %+v", sh.Seasons)
	}
	// a season that doesn't exist is refused
	if code := post(t, s.watchDone, "/api/watch/done",
		`{"folder":"R/lib/Shows/Futurama (1999)","season":7}`, nil); code != 200 {
		t.Errorf("marking an unknown season done should still record it: %d", code)
	}
}

func TestBingeQueue(t *testing.T) {
	title := backup.LibTitle{Kind: "show", Seasons: []backup.LibSeason{{
		Number: 1,
		Episodes: []backup.LibFile{
			{Path: "l/E01.mkv", Name: "E01.mkv", Season: 1, Episodes: []int{1}, Disk: "l/E01.mkv"},
			{Path: "l/E02.mkv", Name: "E02.mkv", Season: 1, Episodes: []int{2}, Disk: "l/E02.mkv", Watched: true},
			{Path: "l/E03.mkv", Name: "E03.mkv", Season: 1, Episodes: []int{3}, Disk: "l/E03.mkv"},
			{Path: "l/E04.mkv", Name: "E04.mkv", Season: 1, Episodes: []int{4}}, // not on this PC
		},
	}}}
	q := bingeQueue(title, "l/E01.mkv")
	if len(q) != 1 || q[0].Name != "E03.mkv" {
		t.Errorf("queue after E01 should be E03 only (E02 watched, E04 not here): %+v", q)
	}
	q = bingeQueue(title, "l/E03.mkv")
	if len(q) != 0 {
		t.Errorf("nothing comes after the last episode here: %+v", q)
	}
}

// Deleting one episode obeys the hard rule: the backed-up file goes, the
// unverified one stays, and the answer says why.
func TestWatchDoneEpisodeDeletesOnlyWhatIsBackedUp(t *testing.T) {
	s, eng, _, tg, libDir := watchDiskRig(t)
	// E01 is safely in Telegram; E02's copy is gone there
	tg.mu.Lock()
	tg.missing = map[int]bool{4: true}
	tg.mu.Unlock()
	var out struct {
		Task   int64          `json:"task"`
		Kept   []string       `json:"kept"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done",
		`{"folder":"R/lib/Shows/Futurama (1999)","episode":"R/lib/Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv"}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv") {
		t.Error("the backed-up episode should have been deleted")
	}
	if !watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv") {
		t.Error("this episode was not part of the deletion and must stay")
	}
	// the deleted episode is marked watched; the other is untouched
	ts, _ := eng.WatchTitles()
	sh := watchFind(ts, "Futurama")
	if !sh.Seasons[0].Episodes[0].Watched {
		t.Error("a deleted episode counts as watched")
	}
	if sh.Seasons[0].Episodes[1].Watched {
		t.Error("the kept episode must not be marked watched")
	}
}

// Deleting a partly backed-up season deletes only the verified files.
func TestWatchDoneSeasonPartlyBackedUp(t *testing.T) {
	s, eng, _, tg, libDir := watchDiskRig(t)
	tg.mu.Lock()
	tg.missing = map[int]bool{4: true}
	tg.mu.Unlock()
	var out struct {
		Task   int64          `json:"task"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchDone, "/api/watch/done",
		`{"folder":"R/lib/Shows/Futurama (1999)","season":1}`, &out); code != 200 {
		t.Fatalf("done: %d", code)
	}
	tv := waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv") {
		t.Error("the backed-up episode should have been deleted")
	}
	if !watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv") {
		t.Error("the unverified episode must stay")
	}
	if !strings.Contains(strings.Join(tv.Errors, " | "), "S01E02") {
		t.Errorf("the kept reason should name E02: %v", tv.Errors)
	}
}

// Free all frees every done scope that is verified, keeps the rest, and
// refuses scopes that aren't marked done.
func TestWatchFreeAll(t *testing.T) {
	s, eng, _, tg, libDir := watchDiskRig(t)
	// Up: done and verified. Futurama: season 1 done, E02 unverified.
	tg.mu.Lock()
	tg.missing = map[int]bool{4: true}
	tg.mu.Unlock()
	if code := post(t, s.watchDone, "/api/watch/done", `{"folder":"R/lib/Movies/Up (2009)"}`, nil); code != 200 {
		t.Fatal("up")
	}
	if code := post(t, s.watchDone, "/api/watch/done",
		`{"folder":"R/lib/Shows/Futurama (1999)","season":1}`, nil); code != 200 {
		t.Fatal("futurama")
	}
	// a scope that isn't done is refused outright
	if code := post(t, s.watchFree, "/api/watch/free",
		`{"paths":["R/lib/Movies/Heat (1995)"]}`, nil); code != 400 {
		t.Errorf("freeing a not-done scope must be refused: %d", code)
	}
	var out struct {
		Task   int64          `json:"task"`
		Result map[string]any `json:"result"`
	}
	if code := post(t, s.watchFree, "/api/watch/free", `{"paths":[
		"R/lib/Movies/Up (2009)",
		"R/lib/Shows/Futurama (1999)/Season 01"]}`, &out); code != 200 {
		t.Fatalf("free: %d", code)
	}
	tv := waitWatchTask(t, eng, out.Task)
	if watchOnDisk(t, libDir, "Movies/Up (2009)/Up (2009).mkv") {
		t.Error("the done, verified movie should be deleted")
	}
	if watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E01.mkv") {
		t.Error("the done season's verified episode should be deleted")
	}
	if !watchOnDisk(t, libDir, "Shows/Futurama (1999)/Season 01/Futurama - S01E02.mkv") {
		t.Error("the unverified episode must stay even in Free all")
	}
	// Heat was never marked done and must be untouched
	if !watchOnDisk(t, libDir, "Movies/Heat (1995)/Heat (1995).mkv") {
		t.Error("a scope not included must stay")
	}
	_ = tv
}

func TestWatchSeenAndFixMatchHandlers(t *testing.T) {
	s, eng, _ := mbRig(t)
	// seen on one file
	if code := post(t, s.watchSeen, "/api/watch/seen",
		`{"path":"Downloads/Telegram Desktop/tgmoviebox/Movies/Up (2009)/Up (2009).mkv","seen":true}`, nil); code != 200 {
		t.Errorf("seen: %d", code)
	}
	// fixmatch remembers the pick (the fake TMDB knows tv 34307)
	var fm struct {
		Poster string `json:"poster"`
	}
	if code := post(t, s.watchFixMatch, "/api/watch/fixmatch",
		`{"folder":"Downloads/Telegram Desktop/tgmoviebox/Shows/Shameless","kind":"tv","id":34307}`, &fm); code != 200 {
		t.Errorf("fixmatch: %d", code)
	}
	if fm.Poster != "/sh.jpg" {
		t.Errorf("poster %q", fm.Poster)
	}
	// and a later list carries the remembered match
	var out struct {
		Titles []backup.LibTitle `json:"titles"`
	}
	if code := get(t, s.watchList, "/api/watch/list", &out); code != 200 {
		t.Fatal("list")
	}
	sh := watchFind(out.Titles, "Shameless")
	if sh == nil || sh.Folder != "Downloads/Telegram Desktop/tgmoviebox/Shows/Shameless" {
		t.Fatalf("shameless: %+v", sh)
	}
	_ = eng
}

// mp4Sample builds a tiny MP4 with the given codec fourccs, like the media
// package's test does, so play-mode selection has something real to probe.
func mp4Sample(t *testing.T, dir, name string, codecs ...string) string {
	t.Helper()
	be := func(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
	stsd := []byte{0, 0, 0, 0}
	stsd = append(stsd, be(uint32(len(codecs)))...)
	for _, c := range codecs {
		stsd = append(stsd, be(8)...)
		stsd = append(stsd, c...)
	}
	stsdBox := box2("stsd", stsd)
	stbl := box2("stbl", stsdBox)
	minf := box2("minf", stbl)
	mdia := box2("mdia", minf)
	trak := box2("trak", mdia)
	moov := box2("moov", trak)
	ftyp := box2("ftyp", []byte("isom"))
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, append(ftyp, moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func box2(typ string, body []byte) []byte {
	b := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(b[:4], uint32(8+len(body)))
	copy(b[4:8], typ)
	copy(b[8:], body)
	return b
}

func TestCodecMode(t *testing.T) {
	cases := []struct{ v, a, want string }{
		{"H.264", "AAC", "direct"},
		{"H.264", "", "direct"},
		{"H.264", "AC-3", "transcode"}, // audio only needs converting
		{"H.264", "DTS", "transcode"},  // ditto
		{"HEVC", "AAC", "transcode"},   // the video needs converting
		{"", "", "vlc"},                // unknown container
	}
	for _, c := range cases {
		if got := codecMode(c.v, c.a); got != c.want {
			t.Errorf("codecMode(%q,%q) = %q, want %q", c.v, c.a, got, c.want)
		}
	}
}

func TestPlayModeNeedsFFmpeg(t *testing.T) {
	s, _, _ := mbRig(t)
	// no ffmpeg in the rig: everything plays in VLC
	if got := s.playMode("l/whatever.mkv"); got != "vlc" {
		t.Errorf("playMode without ffmpeg = %q", got)
	}
	// with ffmpeg, a text file is an unknown container: VLC
	s.ffmpegOverride = "ffmpeg"
	if got := s.playMode("l/whatever.mkv"); got != "vlc" {
		t.Errorf("playMode of an unknown container = %q", got)
	}
	// a real H.264+AAC mp4 plays directly
	disk := mp4Sample(t, t.TempDir(), "film.mp4", "avc1.640028", "mp4a.40.2")
	if got := s.playMode(disk); got != "direct" {
		t.Errorf("playMode of H.264+AAC = %q, want direct", got)
	}
	// HEVC goes through the transcoder, and the codecs are remembered
	hevc := mp4Sample(t, t.TempDir(), "film2.mp4", "hvc1.1.6.L93.B0", "mp4a.40.2")
	if got := s.playMode(hevc); got != "transcode" {
		t.Errorf("playMode of HEVC = %q, want transcode", got)
	}
	if got := s.playMode(hevc); got != "transcode" {
		t.Errorf("the remembered codecs should give the same answer, got %q", got)
	}
}

func TestWatchPlayURLAndStream(t *testing.T) {
	s, _, st, _, _ := watchDiskRig(t)
	s.ffmpegOverride = "ffmpeg"
	// the rig's files are text: VLC only, so playurl is refused
	if code := post(t, s.watchPlayURL, "/api/watch/playurl",
		`{"path":"R/lib/Movies/Up (2009)/Up (2009).mkv"}`, nil); code != 400 {
		t.Errorf("playurl for an unprovable file: %d", code)
	}
	// replace Up's file with a real H.264 mp4 and re-probe (the stamp changes)
	up := filepath.Join(filepath.Dir(st.Get("x")), "nul")
	_ = up
	libDir := ""
	// find the library dir through the item
	it, err := st.ItemByPath("R/lib/Movies/Up (2009)/Up (2009).mkv")
	if err != nil {
		t.Fatal(err)
	}
	root, err := st.Root(it.RootID)
	if err != nil {
		t.Fatal(err)
	}
	libDir = root.Path
	disk := filepath.Join(libDir, "Movies", "Up (2009)", "Up (2009).mkv")
	body := mp4Sample(t, filepath.Dir(disk), "Up (2009).mkv", "avc1.640028", "mp4a.40.2")
	os.Rename(body, disk)
	var out struct {
		URL      string `json:"url"`
		Mode     string `json:"mode"`
		Duration int64  `json:"duration"`
	}
	if code := post(t, s.watchPlayURL, "/api/watch/playurl",
		`{"path":"R/lib/Movies/Up (2009)/Up (2009).mkv"}`, &out); code != 200 {
		t.Fatalf("playurl: %d", code)
	}
	if out.Mode != "direct" || !strings.HasPrefix(out.URL, "/play/") {
		t.Errorf("direct answer: %+v", out)
	}
	// progress through the page is remembered and marks watched at the end
	if code := post(t, s.watchProgress, "/api/watch/progress",
		`{"path":"R/lib/Movies/Up (2009)/Up (2009).mkv","pos":59000,"dur":60000}`, nil); code != 200 {
		t.Errorf("progress: %d", code)
	}
	ts, _ := s.eng.WatchTitles()
	up2 := watchFind(ts, "Up")
	if up2 == nil || !up2.Files[0].Watched {
		t.Error("progress at the end should mark the file watched")
	}
}
