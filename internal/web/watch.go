package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/tgclient"
)

// The Watched tab plays videos in VLC and follows how far they got. tgvault
// starts VLC with its built-in HTTP interface on a loopback port of its own,
// with a password made up for that one session, and reads status.json once a
// second while VLC runs. Only VLC sessions started here are followed; a VLC
// the owner opened by hand isn't.
//
// The position is saved on every poll, because VLC resets time and position
// to 0 as soon as a file ends: the last poll before the end is what tells us
// how far it got.

// vlcPoll is how often a running VLC is asked where playback is.
const vlcPoll = time.Second

// vlcTrack is one file the poller can recognise by the name VLC reports.
type vlcTrack struct {
	name  string // the file's name as VLC reports it (its base name)
	cloud string // its path in the library
}

// tracksOf lists every video of a title the poller can match, so episodes
// opened from the same VLC window are followed too.
func tracksOf(t backup.LibTitle) []vlcTrack {
	var out []vlcTrack
	add := func(f backup.LibFile) {
		out = append(out, vlcTrack{name: strings.ToLower(path.Base(f.Path)), cloud: f.Path})
	}
	for _, f := range t.Files {
		add(f)
	}
	for _, sn := range t.Seasons {
		for _, f := range sn.Episodes {
			add(f)
		}
	}
	return out
}

// vlcStatus is the part of status.json the poller needs.
type vlcStatus struct {
	State       string `json:"state"`
	Time        int64  `json:"time"` // seconds
	Length      int64  `json:"length"`
	Information *struct {
		Category map[string]map[string]string `json:"category"`
	} `json:"information"`
}

// filename is the file playing now, "" when VLC has nothing open.
func (st vlcStatus) filename() string {
	if st.Information == nil {
		return ""
	}
	return st.Information.Category["meta"]["filename"]
}

// fetchVLC asks a VLC's HTTP interface where playback is.
func fetchVLC(client *http.Client, url, pw string) (vlcStatus, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return vlcStatus{}, err
	}
	req.SetBasicAuth("", pw)
	resp, err := client.Do(req)
	if err != nil {
		return vlcStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return vlcStatus{}, errors.New("vlc answered " + strconv.Itoa(resp.StatusCode))
	}
	var st vlcStatus
	err = json.NewDecoder(resp.Body).Decode(&st)
	return st, err
}

// followVLC polls a VLC session and calls save for the file playing, with the
// position and length in milliseconds. It stops when done closes.
func followVLC(client *http.Client, url, pw string, tracks []vlcTrack,
	save func(cloud string, pos, dur int64), done <-chan struct{}, every time.Duration) {

	byName := make(map[string]string, len(tracks))
	for _, tr := range tracks {
		byName[tr.name] = tr.cloud
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		st, err := fetchVLC(client, url, pw)
		if err != nil {
			continue // VLC busy or gone; the next poll tries again
		}
		cloud, ok := byName[strings.ToLower(st.filename())]
		if !ok || st.Length <= 0 {
			continue // something else is playing, or the length isn't known yet
		}
		pos := st.Time
		if pos > st.Length {
			pos = st.Length
		}
		save(cloud, pos*1000, st.Length*1000)
	}
}

// followThisVLC follows a session tgvault started, saving into the engine.
func (s *Server) followThisVLC(port, pw string, tracks []vlcTrack, done <-chan struct{}) {
	client := &http.Client{Timeout: 2 * time.Second}
	url := "http://127.0.0.1:" + port + "/requests/status.json"
	followVLC(client, url, pw, tracks, func(cloud string, pos, dur int64) {
		_ = s.eng.WatchProgress(cloud, pos, dur)
	}, done, vlcPoll)
}

// vlcSession is a VLC tgvault started.
type vlcSession struct {
	cmd  *exec.Cmd
	port string
	pw   string
}

// startVLC opens a file in VLC with its HTTP interface switched on, and
// returns the session for the poller.
func startVLC(exe, file string, startAt int64) (*vlcSession, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	pw, err := randHex(16)
	if err != nil {
		return nil, err
	}
	args := []string{"--extraintf", "http", "--http-host", "127.0.0.1", "--http-port", port,
		"--http-password", pw}
	if startAt > 0 {
		args = append(args, "--start-time", strconv.FormatInt(startAt/1000, 10))
	}
	args = append(args, file)
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &vlcSession{cmd: cmd, port: port, pw: pw}, nil
}

// freePort is a loopback port nothing is listening on (VLC is asked to take it
// just after; a race is unlikely and only costs the tracking, not the film).
func freePort() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port), nil
}

// randHex is random bytes as hex, for the session password.
func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ---- the Watched tab's API ----

// pickWatchFile chooses what Watch opens: the next unwatched episode, or for a
// movie the biggest unwatched file; when everything was watched, the first
// file that is on this PC. It also says where to start: where playback left
// off, unless that file was already watched.
func pickWatchFile(t backup.LibTitle) (backup.LibFile, int64, bool) {
	type cand struct {
		f    backup.LibFile
		next bool // an episode later in the list comes after an earlier one
	}
	var cands []cand
	for _, f := range t.Files {
		cands = append(cands, cand{f: f})
	}
	for _, sn := range t.Seasons {
		for _, f := range sn.Episodes {
			cands = append(cands, cand{f: f})
		}
	}
	if t.Kind != "movie" {
		// keep the listed order (season by season, episode by episode)
	} else {
		sort.SliceStable(cands, func(i, j int) bool { return cands[i].f.Size > cands[j].f.Size })
	}
	var here []cand
	for _, c := range cands {
		if c.f.Disk == "" {
			continue
		}
		here = append(here, c)
		if !c.f.Watched {
			start := int64(0)
			if c.f.Pos > 5_000 && c.f.Dur > 0 {
				start = c.f.Pos
			}
			return c.f, start, true
		}
	}
	if len(here) > 0 {
		return here[0].f, 0, true
	}
	return backup.LibFile{}, 0, false
}

// watchList answers with every library title, its watched state, what of it
// is on this PC, and what TMDB knows about it. Posters and ids come from what
// was learned before; titles not seen yet are looked up in the background and
// the page asks again (pending), exactly like the library list does.
func (s *Server) watchList(w http.ResponseWriter, r *http.Request) {
	lib, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	type titleM struct {
		backup.LibTitle
		TMDB   int    `json:"tmdb,omitempty"`
		Poster string `json:"poster,omitempty"`
	}
	meta := s.loadMeta()
	out := make([]titleM, len(lib))
	var missing []backup.LibTitle
	for i, t := range lib {
		m := titleM{LibTitle: t}
		s.mb.mu.Lock()
		known, ok := meta[s.metaKey(t)]
		s.mb.mu.Unlock()
		if ok {
			m.TMDB, m.Poster = known.TMDB, known.Poster
		} else {
			missing = append(missing, t)
		}
		out[i] = m
	}
	pending := false
	if len(missing) > 0 {
		if c, err := s.mbTMDB(); err == nil {
			pending = true
			s.mb.mu.Lock()
			busy := s.mb.resolving
			s.mb.resolving = true
			s.mb.mu.Unlock()
			if !busy {
				go func() {
					defer func() { s.mb.mu.Lock(); s.mb.resolving = false; s.mb.mu.Unlock() }()
					sem := make(chan struct{}, 4)
					var wg sync.WaitGroup
					for _, t := range missing {
						wg.Add(1)
						go func(t backup.LibTitle) {
							defer wg.Done()
							sem <- struct{}{}
							defer func() { <-sem }()
							ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer cancel()
							if id, poster := s.resolve(ctx, c, t); id > 0 {
								s.setMeta(s.metaKey(t), libMeta{id, poster})
							}
						}(t)
					}
					wg.Wait()
				}()
			}
		}
	}
	s.mb.mu.Lock()
	pending = pending || s.mb.refreshing
	s.mb.mu.Unlock()
	writeJSON(w, map[string]any{"titles": out, "pending": pending, "vlc": vlcPath() != ""})
}

// watchOpen starts VLC on the title's next unwatched file, from where
// playback left off, and follows the progress while it plays.
func (s *Server) watchOpen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
	}
	if err := readJSON(r, &body); err != nil || body.Folder == "" {
		fail(w, 400, "bad request")
		return
	}
	titles, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	var title *backup.LibTitle
	for i := range titles {
		if titles[i].Folder == body.Folder {
			title = &titles[i]
			break
		}
	}
	if title == nil {
		fail(w, 404, "that title isn't in the library")
		return
	}
	f, startAt, ok := pickWatchFile(*title)
	if !ok {
		fail(w, 400, "none of its files is on this PC")
		return
	}
	exe := vlcPath()
	if exe == "" {
		fail(w, 400, "VLC isn't installed on this PC")
		return
	}
	sess, err := startVLC(exe, f.Disk, startAt)
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	tracks := tracksOf(*title)
	done := make(chan struct{})
	go func() {
		_ = sess.cmd.Wait()
		close(done)
	}()
	go s.followThisVLC(sess.port, sess.pw, tracks, done)
	writeJSON(w, map[string]any{"name": f.Name, "pid": sess.cmd.Process.Pid,
		"file": f.Path, "startAt": startAt})
}

// watchDone marks a title (or one season of a show) watched and frees this
// PC's copy of it. Nothing is ever deleted without a verified copy in
// Telegram: the plan below, and then the freeing task itself, both re-check
// every file against Telegram first — a file that isn't safely backed up is
// kept, with the reason said. A title that isn't fully backed up is still
// recorded as watched; only the deleting depends on the backups.
func (s *Server) watchDone(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
		Season int    `json:"season,omitempty"` // one season of a show, 0 = the whole title
	}
	if err := readJSON(r, &body); err != nil || body.Folder == "" {
		fail(w, 400, "bad request")
		return
	}
	prefix := body.Folder
	if body.Season > 0 {
		prefix = fmt.Sprintf("%s/Season %02d", body.Folder, body.Season)
	}
	// what can go, and what must stay, said before anything happens
	plan, perr := s.eng.PlanFreeMany([]string{prefix})
	var merr error
	if body.Season > 0 {
		merr = s.eng.WatchMarkSeasonDone(body.Folder, body.Season)
	} else {
		merr = s.eng.WatchMarkDone(body.Folder)
	}
	if merr != nil {
		fail(w, 400, tgclient.Friendly(merr))
		return
	}
	task, err := s.eng.FreeSpaceMany(r.Context(), []string{prefix})
	note := ""
	if perr != nil {
		note = tgclient.Friendly(perr)
	} else if err != nil {
		note = tgclient.Friendly(err)
	}
	kept := plan.Kept
	if kept == nil {
		kept = []string{}
	}
	out := map[string]any{"task": task, "note": note,
		"free": map[string]any{"files": len(plan.Candidates), "bytes": plan.Bytes}, "kept": kept}
	// Freeing runs as a task; for a film or a season it finishes in seconds,
	// so wait for it and say plainly what was freed and what was kept.
	if task > 0 {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var done *backup.TaskView
			for _, tv := range s.eng.Status().Tasks {
				if tv.ID == task {
					tvv := tv
					done = &tvv
				}
			}
			if done != nil && done.Finished {
				if done.Errors == nil {
					done.Errors = []string{}
				}
				out["result"] = map[string]any{"notes": done.Notes, "kept": done.Errors}
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	writeJSON(w, out)
}

// watchForget takes a title off the watched list without touching any file.
func (s *Server) watchForget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
	}
	if err := readJSON(r, &body); err != nil || body.Folder == "" {
		fail(w, 400, "bad request")
		return
	}
	if err := s.eng.WatchForget(body.Folder); err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}
