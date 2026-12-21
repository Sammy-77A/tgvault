package web

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sammy-77A/tgvault/internal/backup"
	"github.com/Sammy-77A/tgvault/internal/media"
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

// startVLC opens files in VLC (the rest queue in its playlist, so a binge
// continues without coming back to the tab) with its HTTP interface switched
// on, and returns the session for the poller.
func startVLC(exe string, files []string, startAt int64) (*vlcSession, error) {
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
	args = append(args, files...)
	cmd := exec.Command(exe, args...)
	hideConsole(cmd)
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

// ---- choosing what to watch ----

// orderedEpisodes lists a show's episodes in watching order: season by
// season, episode by episode.
func orderedEpisodes(t backup.LibTitle) []backup.LibFile {
	var out []backup.LibFile
	for _, sn := range t.Seasons {
		out = append(out, sn.Episodes...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Season != out[j].Season {
			return out[i].Season < out[j].Season
		}
		ea, eb := 0, 0
		if len(out[i].Episodes) > 0 {
			ea = out[i].Episodes[0]
		}
		if len(out[j].Episodes) > 0 {
			eb = out[j].Episodes[0]
		}
		return ea < eb
	})
	return out
}

// nextOf is the next unwatched episode of a show, in watching order.
func nextOf(t backup.LibTitle) (season, ep int, path, name string, ok bool) {
	for _, f := range orderedEpisodes(t) {
		if len(f.Episodes) == 0 || f.Watched {
			continue
		}
		return f.Season, f.Episodes[0], f.Path, f.Name, true
	}
	return 0, 0, "", "", false
}

// findWatchTitle locates a merged title by any of its folders.
func findWatchTitle(titles []backup.LibTitle, folder string) *backup.LibTitle {
	for i := range titles {
		for _, f := range titles[i].WatchFolders() {
			if f == folder {
				return &titles[i]
			}
		}
	}
	return nil
}

// markPlayModes fills in how each local file of a title plays in the page.
func markPlayModes(s *Server, t *backup.LibTitle) {
	set := func(f *backup.LibFile) {
		if f.Disk != "" {
			f.Play = s.playMode(f.Disk)
			v, a := media.ProbeVideo(f.Disk)
			f.Codecs = strings.TrimSpace(v)
			if a != "" {
				if f.Codecs != "" {
					f.Codecs += "+"
				}
				f.Codecs += a
			}
		}
	}
	for i := range t.Files {
		set(&t.Files[i])
	}
	for si := range t.Seasons {
		for ei := range t.Seasons[si].Episodes {
			set(&t.Seasons[si].Episodes[ei])
		}
	}
}

// watchList answers with every library title, its watched state, what of it
// is on this PC, what it would free when done, and the next episode to play.
// Posters and ids come from what was learned before; titles not seen yet are
// looked up in the background and the page asks again (pending), exactly like
// the library list does.
func (s *Server) watchList(w http.ResponseWriter, r *http.Request) {
	lib, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	type freeInfo struct {
		Files int   `json:"files"`
		Bytes int64 `json:"bytes"`
	}
	type watchNext struct {
		Season  int    `json:"season"`
		Episode int    `json:"episode"`
		Path    string `json:"path"`
		Name    string `json:"name"`
		Local   bool   `json:"local"`
	}
	type titleM struct {
		backup.LibTitle
		TMDB        int               `json:"tmdb,omitempty"`
		Poster      string            `json:"poster,omitempty"`
		Next        *watchNext        `json:"next,omitempty"`
		FreeTitle   *freeInfo         `json:"freeTitle,omitempty"`
		FreeSeasons map[int]*freeInfo `json:"freeSeasons,omitempty"`
	}
	meta := s.loadMeta()
	out := make([]titleM, len(lib))
	var missing []backup.LibTitle
	for i, t := range lib {
		m := titleM{LibTitle: t}
		markPlayModes(s, &m.LibTitle)
		s.mb.mu.Lock()
		known, ok := meta[s.metaKey(t)]
		s.mb.mu.Unlock()
		if ok {
			m.TMDB, m.Poster = known.TMDB, known.Poster
		} else {
			missing = append(missing, t)
		}
		if t.Kind == "show" {
			if sn, ep, path, name, ok := nextOf(t); ok {
				local := false
				for _, f := range orderedEpisodes(t) {
					if f.Path == path {
						local = f.Disk != ""
						break
					}
				}
				m.Next = &watchNext{Season: sn, Episode: ep, Path: path, Name: name, Local: local}
			}
		}
		// what marking this done would free, said up front; the plan is
		// local-only, so this is cheap and never talks to Telegram
		collect := func(prefixes []string) *freeInfo {
			plan, err := s.eng.PlanFreeMany(prefixes)
			if err != nil || len(plan.Candidates) == 0 {
				return nil
			}
			return &freeInfo{Files: len(plan.Candidates), Bytes: plan.Bytes}
		}
		if t.State == "done" && t.LocalSize > 0 {
			m.FreeTitle = collect(t.WatchFolders())
		}
		if t.State != "" {
			for _, sn := range t.Seasons {
				if sn.State != "done" || sn.Number <= 0 {
					continue
				}
				var prefixes []string
				for _, f := range t.WatchFolders() {
					prefixes = append(prefixes, fmt.Sprintf("%s/Season %02d", f, sn.Number))
				}
				if fi := collect(prefixes); fi != nil {
					if m.FreeSeasons == nil {
						m.FreeSeasons = map[int]*freeInfo{}
					}
					m.FreeSeasons[sn.Number] = fi
				}
			}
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
	finished := 0
	for _, t := range lib {
		if t.State == "done" {
			finished++
		}
	}
	writeJSON(w, map[string]any{"titles": out, "pending": pending, "vlc": vlcPath() != "",
		"ffmpeg": s.ffmpegPath() != "", "ffmpegBusy": s.st.Get("ffmpeg.dl") == "busy",
		"ffmpegErr": s.st.Get("ffmpeg.dlerr"),
		"encoder":   s.hwEncoder(),
		"stats":     map[string]any{"hours": float64(s.eng.WatchedMinutes()) / 3600000, "finished": finished}})
}

// bingeQueue lists the local unwatched episodes that come after one, in
// watching order, so they can queue in VLC's playlist.
func bingeQueue(t backup.LibTitle, chosen string) []backup.LibFile {
	var out []backup.LibFile
	past := false
	for _, c := range orderedEpisodes(t) {
		if c.Path == chosen {
			past = true
			continue
		}
		if past && c.Disk != "" && !c.Watched {
			out = append(out, c)
		}
	}
	return out
}

// watchOpen starts VLC playing a file of the title — the chosen one, or the
// next unwatched one — from where playback left off. With queue, the
// following unwatched episodes queue in VLC's playlist, so a binge continues
// without coming back to the tab; the poller keeps tracking every item.
func (s *Server) watchOpen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
		Path   string `json:"path,omitempty"`
		Queue  bool   `json:"queue,omitempty"`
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
	title := findWatchTitle(titles, body.Folder)
	if title == nil {
		fail(w, 404, "that title isn't in the library")
		return
	}
	var f backup.LibFile
	var startAt int64
	if body.Path != "" {
		found := false
		for _, c := range append(orderedEpisodes(*title), title.Files...) {
			if c.Path == body.Path {
				f, found = c, true
				break
			}
		}
		if !found {
			fail(w, 404, "that episode isn't part of the title")
			return
		}
		if f.Disk == "" {
			fail(w, 400, "that episode isn't on this PC")
			return
		}
		if !f.Watched && f.Pos > 5_000 && f.Dur > 0 {
			startAt = f.Pos
		}
	} else {
		var ok bool
		if f, startAt, ok = pickWatchFile(*title); !ok {
			fail(w, 400, "none of its files is on this PC")
			return
		}
	}
	// the binge queue: every local unwatched episode after this one, in order
	var queue []backup.LibFile
	if body.Queue && title.Kind == "show" {
		queue = bingeQueue(*title, f.Path)
	}
	exe := vlcPath()
	if exe == "" {
		fail(w, 400, "VLC isn't installed on this PC")
		return
	}
	files := []string{f.Disk}
	for _, c := range queue {
		files = append(files, c.Disk)
	}
	sess, err := startVLC(exe, files, startAt)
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
		"file": f.Path, "startAt": startAt, "queued": len(queue)})
}

// watchDone marks a title (or one season, or one episode) watched and frees
// this PC's copy of it. Nothing is ever deleted without a verified copy in
// Telegram: the plan below, and then the freeing task itself, both re-check
// every file against Telegram first — a file that isn't safely backed up is
// kept, with the reason said. A title that isn't fully backed up is still
// recorded as watched; only the deleting depends on the backups.
func (s *Server) watchDone(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder  string `json:"folder"`
		Season  int    `json:"season,omitempty"`  // one season of a show, 0 = the whole title
		Episode string `json:"episode,omitempty"` // one exact file
	}
	if err := readJSON(r, &body); err != nil || body.Folder == "" {
		fail(w, 400, "bad request")
		return
	}
	var prefixes []string
	var merr error
	switch {
	case body.Episode != "":
		if !s.eng.WatchInLibrary(body.Episode) {
			fail(w, 400, "that isn't in the library")
			return
		}
		prefixes = []string{body.Episode}
		merr = s.eng.WatchSetSeen(body.Episode, true)
	default:
		titles, err := s.eng.WatchTitles()
		if err != nil {
			fail(w, 500, tgclient.Friendly(err))
			return
		}
		title := findWatchTitle(titles, body.Folder)
		if title == nil {
			fail(w, 404, "that title isn't in the library")
			return
		}
		for _, f := range title.WatchFolders() {
			if body.Season > 0 {
				prefixes = append(prefixes, fmt.Sprintf("%s/Season %02d", f, body.Season))
			} else {
				prefixes = append(prefixes, f)
			}
		}
		if body.Season > 0 {
			merr = s.eng.WatchMarkSeasonDone(body.Folder, body.Season)
		} else {
			merr = s.eng.WatchMarkDone(body.Folder)
		}
	}
	if merr != nil {
		fail(w, 400, tgclient.Friendly(merr))
		return
	}
	s.freeAfterMark(w, r, prefixes)
}

// watchFree frees the copies of several finished titles and seasons at once
// (the Ready to free up row's Free all), under the same rule: only what a
// verified Telegram copy backs may be deleted, and every kept file is said
// with its reason.
func (s *Server) watchFree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paths []string `json:"paths"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Paths) == 0 {
		fail(w, 400, "bad request")
		return
	}
	// only scopes that are actually marked done may be freed here
	titles, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	allowed := map[string]bool{}
	for _, t := range titles {
		if t.State == "done" {
			for _, f := range t.WatchFolders() {
				allowed[f] = true
			}
		}
		for _, sn := range t.Seasons {
			if sn.State != "done" {
				continue
			}
			for _, f := range t.WatchFolders() {
				allowed[fmt.Sprintf("%s/Season %02d", f, sn.Number)] = true
			}
		}
	}
	for _, p := range body.Paths {
		if !allowed[p] {
			fail(w, 400, "that scope isn't marked done: "+p)
			return
		}
	}
	s.freeAfterMark(w, r, body.Paths)
}

// freeAfterMark plans, starts the freeing task and waits to say plainly what
// was freed and what was kept.
func (s *Server) freeAfterMark(w http.ResponseWriter, r *http.Request, prefixes []string) {
	// what can go, and what must stay, said before anything happens
	plan, perr := s.eng.PlanFreeMany(prefixes)
	task, err := s.eng.FreeSpaceMany(r.Context(), prefixes)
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

// watchSeen marks one episode or a whole season watched or not, by hand.
func (s *Server) watchSeen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path   string `json:"path,omitempty"`
		Folder string `json:"folder,omitempty"`
		Season int    `json:"season,omitempty"`
		Seen   bool   `json:"seen"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, 400, "bad request")
		return
	}
	var err error
	switch {
	case body.Path != "":
		err = s.eng.WatchSetSeen(body.Path, body.Seen)
	case body.Folder != "" && body.Season > 0:
		err = s.eng.WatchSetSeasonSeen(body.Folder, body.Season, body.Seen)
	default:
		fail(w, 400, "bad request")
		return
	}
	if err != nil {
		fail(w, 400, tgclient.Friendly(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// watchTitle answers the detail view: the merged title with every episode's
// state, what TMDB knows about the title, and, for shows, each season's
// episode list with TMDB names and thumbnails merged in.
func (s *Server) watchTitle(w http.ResponseWriter, r *http.Request) {
	folder := r.URL.Query().Get("folder")
	if folder == "" {
		fail(w, 400, "bad request")
		return
	}
	titles, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	title := findWatchTitle(titles, folder)
	if title == nil {
		fail(w, 404, "that title isn't in the library")
		return
	}
	markPlayModes(s, title)
	out := map[string]any{"title": title}
	c, cerr := s.mbTMDB()
	if cerr != nil {
		writeJSON(w, out) // no key: the page still works, without TMDB info
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	id := 0
	meta := s.loadMeta()
	known, ok := meta[s.metaKey(*title)]
	if ok {
		id = known.TMDB
	} else if fid, poster := s.resolve(ctx, c, *title); fid > 0 {
		id = fid
		s.setMeta(s.metaKey(*title), libMeta{id, poster})
	}
	if id <= 0 {
		writeJSON(w, out)
		return
	}
	tvPath := "/movie/"
	if title.Kind == "show" {
		tvPath = "/tv/"
	}
	raw, err := c.Raw(ctx, tvPath+strconv.Itoa(id), nil, 6*time.Hour)
	if err != nil {
		writeJSON(w, out)
		return
	}
	var d struct {
		tmdbRow
		Tagline string `json:"tagline"`
		Runtime int    `json:"runtime"`
		Episode []int  `json:"episode_run_time"`
		Status  string `json:"status"`
		Genres  []struct {
			Name string `json:"name"`
		} `json:"genres"`
		Seasons []struct {
			Number   int    `json:"season_number"`
			Name     string `json:"name"`
			Episodes int    `json:"episode_count"`
		} `json:"seasons"`
	}
	if json.Unmarshal(raw, &d) != nil {
		writeJSON(w, out)
		return
	}
	runtime := d.Runtime
	if runtime == 0 && len(d.Episode) > 0 {
		runtime = d.Episode[0]
	}
	var genres []string
	for _, g := range d.Genres {
		genres = append(genres, g.Name)
	}
	detail := map[string]any{"id": id, "overview": d.Overview, "rating": d.Vote,
		"backdrop": d.Backdrop, "poster": d.Poster, "runtime": runtime,
		"genres": genres, "status": d.Status, "tagline": d.Tagline}
	out["detail"] = detail
	if title.Kind != "show" {
		writeJSON(w, out)
		return
	}
	// the seasons TMDB lists, with the library's files merged in
	type epM struct {
		Number   int             `json:"number"`
		Name     string          `json:"name"`
		Overview string          `json:"overview,omitempty"`
		Still    string          `json:"still,omitempty"`
		Runtime  int             `json:"runtime,omitempty"`
		Air      string          `json:"air,omitempty"`
		File     *backup.LibFile `json:"file,omitempty"`
	}
	type seasonM struct {
		Number   int    `json:"number"`
		Name     string `json:"name"`
		Episodes []epM  `json:"episodes"`
	}
	libByNum := map[int]backup.LibSeason{}
	for _, sn := range title.Seasons {
		libByNum[sn.Number] = sn
	}
	var seasons []seasonM
	for _, ts := range d.Seasons {
		if ts.Number == 0 && len(d.Seasons) > 1 {
			continue
		}
		sm := seasonM{Number: ts.Number, Name: ts.Name}
		_, inLib := libByNum[ts.Number]
		if !inLib && ts.Episodes == 0 {
			continue
		}
		sraw, err := c.Raw(ctx, "/tv/"+strconv.Itoa(id)+"/season/"+strconv.Itoa(ts.Number), nil, 6*time.Hour)
		if err == nil {
			var sd struct {
				Episodes []struct {
					Number   int    `json:"episode_number"`
					Name     string `json:"name"`
					Overview string `json:"overview"`
					Still    string `json:"still_path"`
					Runtime  int    `json:"runtime"`
					Air      string `json:"air_date"`
				} `json:"episodes"`
			}
			if json.Unmarshal(sraw, &sd) == nil {
				byNum := map[int]backup.LibFile{}
				if sn, ok := libByNum[ts.Number]; ok {
					for _, f := range sn.Episodes {
						for _, n := range f.Episodes {
							byNum[n] = f
						}
					}
				}
				for _, e := range sd.Episodes {
					m := epM{Number: e.Number, Name: e.Name, Overview: e.Overview,
						Still: e.Still, Runtime: e.Runtime, Air: e.Air}
					if f, ok := byNum[e.Number]; ok {
						fc := f
						m.File = &fc
					}
					sm.Episodes = append(sm.Episodes, m)
				}
			}
		}
		// episodes the library has that TMDB doesn't list
		if sn, ok := libByNum[ts.Number]; ok {
			listed := map[int]bool{}
			for _, e := range sm.Episodes {
				listed[e.Number] = true
			}
			for _, f := range sn.Episodes {
				for _, n := range f.Episodes {
					if listed[n] {
						continue
					}
					fc := f
					sm.Episodes = append(sm.Episodes, epM{Number: n, Name: f.Name, File: &fc})
				}
			}
			sort.SliceStable(sm.Episodes, func(i, j int) bool { return sm.Episodes[i].Number < sm.Episodes[j].Number })
		}
		seasons = append(seasons, sm)
	}
	// seasons the library has that TMDB doesn't
	seen := map[int]bool{}
	for _, s := range seasons {
		seen[s.Number] = true
	}
	for _, sn := range title.Seasons {
		if seen[sn.Number] {
			continue
		}
		sm := seasonM{Number: sn.Number, Name: fmt.Sprintf("Season %02d", sn.Number)}
		for _, f := range sn.Episodes {
			for _, n := range f.Episodes {
				fc := f
				sm.Episodes = append(sm.Episodes, epM{Number: n, Name: f.Name, File: &fc})
			}
		}
		seasons = append(seasons, sm)
	}
	sort.SliceStable(seasons, func(i, j int) bool { return seasons[i].Number < seasons[j].Number })
	out["seasons"] = seasons
	writeJSON(w, out)
}

// watchFixMatch remembers the TMDB entry the owner picked for a title, so
// posters and info come out right from then on.
func (s *Server) watchFixMatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
		Kind   string `json:"kind"` // "movie" or "tv" (TMDB's word)
		ID     int    `json:"id"`
	}
	if err := readJSON(r, &body); err != nil || body.Folder == "" || body.ID <= 0 || (body.Kind != "movie" && body.Kind != "tv") {
		fail(w, 400, "bad request")
		return
	}
	titles, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	title := findWatchTitle(titles, body.Folder)
	if title == nil {
		fail(w, 404, "that title isn't in the library")
		return
	}
	c, err := s.mbTMDB()
	if err != nil {
		fail(w, 400, tgclient.Friendly(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	raw, err := c.Raw(ctx, "/"+body.Kind+"/"+strconv.Itoa(body.ID), nil, 6*time.Hour)
	if err != nil {
		fail(w, 502, tgclient.Friendly(err))
		return
	}
	var d struct {
		tmdbRow
	}
	if json.Unmarshal(raw, &d) != nil {
		fail(w, 502, "TMDB sent something unreadable")
		return
	}
	s.loadMeta()
	s.setMeta(s.metaKey(*title), libMeta{body.ID, d.Poster})
	writeJSON(w, map[string]any{"poster": d.Poster, "backdrop": d.Backdrop, "rating": d.Vote,
		"overview": d.Overview, "title": d.Title, "year": yearOf(d.First)})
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

// ---- playing in the page ----

// ffmpegPath finds ffmpeg: the PATH first, then tools/ffmpeg.exe in the data
// dir (the place the Watched tab's download action puts it). "" when absent.
func (s *Server) ffmpegPath() string {
	if s.ffmpegOverride != "" {
		return s.ffmpegOverride
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	p := filepath.Join(s.eng.DataDir(), "tools", "ffmpeg.exe")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// fileStamp changes when the file changes, so codec caches re-probe.
func fileStamp(p string) string {
	st, err := os.Stat(p)
	if err != nil {
		return "?"
	}
	return fmt.Sprintf("%d:%d", st.Size(), st.ModTime().Unix())
}

// codecMode is how a codec combination plays: directly, or through the
// transcoder (which copies the video when only the audio needs converting).
func codecMode(v, a string) string {
	switch {
	case v == "" && a == "":
		return "vlc" // an unknown container; VLC reads everything
	case media.IsVideoCodecPlayable(v) && (a == "" || media.IsAudioCodecPlayable(a)):
		return "direct"
	default:
		return "transcode"
	}
}

// playMode decides how a file plays in the page, remembering the codecs so
// the headers are read once per version of the file.
func (s *Server) playMode(disk string) string {
	if s.ffmpegPath() == "" {
		return "vlc"
	}
	key := "mb.codec:" + disk
	stamp := fileStamp(disk)
	if v := s.st.Get(key); v != "" {
		parts := strings.SplitN(v, "|", 3)
		if len(parts) == 3 && parts[2] == stamp {
			return codecMode(parts[0], parts[1])
		}
	}
	v, a := media.ProbeVideo(disk)
	_ = s.st.Set(key, fmt.Sprintf("%s|%s|%s", v, a, stamp))
	return codecMode(v, a)
}

// ffprobePath finds ffprobe next to ffmpeg (the builds ship both).
func (s *Server) ffprobePath() string {
	if s.ffprobeOverride != "" {
		return s.ffprobeOverride
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	p := filepath.Join(s.eng.DataDir(), "tools", "ffprobe.exe")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// playDuration reads a file's true running time with ffprobe, in seconds
// (0 when neither ffprobe nor ffmpeg could say).
func (s *Server) playDuration(disk string) float64 {
	key := "mb.dur:" + disk
	stamp := fileStamp(disk)
	if v := s.st.Get(key); v != "" {
		parts := strings.SplitN(v, "|", 2)
		if len(parts) == 2 && parts[1] == stamp {
			sec, _ := strconv.ParseFloat(parts[0], 64)
			return sec
		}
	}
	sec := 0.0
	if ff := s.ffprobePath(); ff != "" {
		cmd := exec.Command(ff, "-v", "error", "-show_entries", "format=duration",
			"-of", "csv=p=0", disk)
		hideConsole(cmd)
		out, err := cmd.CombinedOutput()
		if err == nil {
			sec, _ = strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
		}
	}
	if sec == 0 {
		// ffprobe wasn't there: read ffmpeg's own answer
		cmd := exec.Command(s.ffmpegPath(), "-i", disk)
		hideConsole(cmd)
		out, err := cmd.CombinedOutput()
		if err == nil || strings.Contains(string(out), "Duration:") {
			m := regexp.MustCompile(`Duration: (\d+):(\d+):([\d.]+)`).FindStringSubmatch(string(out))
			if m != nil {
				var h, mn int
				var f float64
				fmt.Sscanf(m[1], "%d", &h)
				fmt.Sscanf(m[2], "%d", &mn)
				fmt.Sscanf(m[3], "%f", &f)
				sec = float64(h*3600+mn*60) + f
			}
		}
	}
	_ = s.st.Set(key, fmt.Sprintf("%f|%s", sec, stamp))
	return sec
}

// watchPlayURL answers with the link the page's player opens: the file
// itself when the browser can decode it, the transcoder when it can't.
func (s *Server) watchPlayURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path     string  `json:"path"`
		SS       float64 `json:"ss,omitempty"`
		Pipeline string  `json:"pipeline,omitempty"` // "direct" or "hls", the page's choice
	}
	if err := readJSON(r, &body); err != nil || body.Path == "" {
		fail(w, 400, "bad request")
		return
	}
	titles, err := s.eng.WatchTitles()
	if err != nil {
		fail(w, 500, tgclient.Friendly(err))
		return
	}
	var disk string
	for _, t := range titles {
		for _, f := range append(orderedEpisodes(t), t.Files...) {
			if f.Path == body.Path {
				disk = f.Disk
			}
		}
	}
	if disk == "" {
		fail(w, 404, "that episode isn't on this PC")
		return
	}
	mode := s.playMode(disk)
	if mode == "vlc" {
		fail(w, 400, "this file plays in VLC only (transcoding needs ffmpeg)")
		return
	}
	if body.Pipeline == "" {
		body.Pipeline = "direct"
	}
	if body.Pipeline == "direct" && mode == "transcode" {
		// the page asked for direct play of a file that needs converting
		body.Pipeline = "hls"
	}
	video, audio := media.ProbeVideo(disk)
	codecs := strings.TrimSpace(video)
	if audio != "" {
		if codecs != "" {
			codecs += "+"
		}
		codecs += audio
	}
	key := s.plays.addLocal(disk)
	name := path.Base(disk)
	link := "/play/" + key + "/" + url.PathEscape(name)
	if body.Pipeline == "hls" {
		link = "/api/watch/hls/" + key + "/index.m3u8"
	}
	writeJSON(w, map[string]any{"url": link, "pipeline": body.Pipeline, "mode": mode,
		"codecs": codecs, "duration": s.playDuration(disk)})
}

// watchStream serves a file the browser can't decode as it is converted:
// the video is copied when only the audio needs converting, and re-encoded
// to H.264 when the video itself can't be played. Playback starts at ss;
// seeking asks for a new stream from the new spot. The conversion ends when
// the page stops listening.
func (s *Server) watchStream(w http.ResponseWriter, r *http.Request) {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err != nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	key := r.URL.Query().Get("key")
	k, ok := s.plays.get(key)
	if !ok || k.local == "" {
		http.Error(w, "this link has expired", http.StatusNotFound)
		return
	}
	// seeking replaces the conversion: stop the previous one for this link
	// so processes don't pile up (the request context below does the rest
	// when the page stops listening)
	if prev, loaded := s.transcodes.Load(key); loaded {
		if kill, ok := prev.(func()); ok && kill != nil {
			kill()
		}
	}
	v, a := media.ProbeVideo(k.local)
	ff := s.ffmpegPath()
	if ff == "" {
		http.Error(w, "transcoding needs ffmpeg", http.StatusServiceUnavailable)
		return
	}
	args := []string{"-v", "error"}
	if qstart := r.URL.Query().Get("start"); qstart != "" && qstart != "0" {
		args = append(args, "-ss", qstart)
	}
	args = append(args, "-i", k.local, "-map", "0:v:0")
	if a != "" {
		args = append(args, "-map", "0:a:0")
	} else {
		args = append(args, "-an")
	}
	if media.IsVideoCodecPlayable(v) {
		args = append(args, "-c:v", "copy")
	} else {
		// pix_fmt yuv420p: sources are often 10-bit (x265), and browsers
		// can't decode High10 H.264 - they would show a black picture
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-pix_fmt", "yuv420p")
	}
	if a != "" && !media.IsAudioCodecPlayable(a) {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	} else if a != "" {
		args = append(args, "-c:a", "copy")
	}
	args = append(args, "-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1")
	cmd := exec.CommandContext(r.Context(), ff, args...)
	hideConsole(cmd)
	stop := func() { _ = cmd.Process.Kill() }
	s.transcodes.Store(key, stop)
	defer s.transcodes.Delete(key)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, tgclient.Friendly(err), 500)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, tgclient.Friendly(err), 500)
		return
	}
	defer func() {
		_ = cmd.Wait()
	}()
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, pipe)
}

// watchProgress remembers where the page's player left off (milliseconds).
func (s *Server) watchProgress(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Pos  int64  `json:"pos"`
		Dur  int64  `json:"dur"`
	}
	if err := readJSON(r, &body); err != nil || body.Path == "" {
		fail(w, 400, "bad request")
		return
	}
	if !s.eng.WatchInLibrary(body.Path) {
		fail(w, 400, "that isn't in the library")
		return
	}
	if err := s.eng.WatchProgress(body.Path, body.Pos, body.Dur); err != nil {
		fail(w, 400, tgclient.Friendly(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// watchFFmpeg downloads the public ffmpeg build into the data dir's tools
// folder, once, so files the browser can't decode play in the page. The
// download runs in the background; the list answer says when it's done.
func (s *Server) watchFFmpeg(w http.ResponseWriter, r *http.Request) {
	if s.ffmpegPath() != "" {
		writeJSON(w, map[string]any{"ready": true})
		return
	}
	if s.st.Get("ffmpeg.dl") == "busy" {
		writeJSON(w, map[string]any{"started": true})
		return
	}
	_ = s.st.Set("ffmpeg.dl", "busy")
	_ = s.st.Delete("ffmpeg.dlerr")
	dir := s.eng.DataDir()
	go func() {
		defer func() { _ = s.st.Delete("ffmpeg.dl") }()
		if err := downloadFFmpeg(dir); err != nil {
			_ = s.st.Set("ffmpeg.dlerr", tgclient.Friendly(err))
		}
	}()
	writeJSON(w, map[string]any{"started": true})
}

// ffmpegZip is the public build the Watched tab downloads (an essentials
// build; tgvault doesn't bundle or redistribute ffmpeg).
const ffmpegZip = "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip"

func downloadFFmpeg(dir string) error {
	req, err := http.NewRequest(http.MethodGet, ffmpegZip, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the ffmpeg download answered %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, "ffmpeg-*.zip")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	z, err := zip.OpenReader(tmpPath)
	if err != nil {
		return err
	}
	defer z.Close()
	// both tools ship in the build; ffprobe answers the true duration
	if err := os.MkdirAll(filepath.Join(dir, "tools"), 0o700); err != nil {
		return err
	}
	for _, want := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		var exe *zip.File
		for _, f := range z.File {
			if strings.HasSuffix(f.Name, "/bin/"+want) {
				exe = f
				break
			}
		}
		if exe == nil {
			return errors.New("the ffmpeg download had no " + want)
		}
		src, err := exe.Open()
		if err != nil {
			return err
		}
		dst, err := os.Create(filepath.Join(dir, "tools", want))
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		dst.Close()
		src.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
