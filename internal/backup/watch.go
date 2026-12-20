package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sammy-77A/tgvault/internal/media"
)

// The Watched tab: movies and shows of the library that are on this PC, with
// how far the owner has got in them. The PC app starts VLC itself (the web
// layer), and VLC's playback position arrives here through WatchProgress.
//
// All state lives in the settings store under watch.* keys, so nothing in the
// backup logic changes. The keys are separate from the phone's mb.pos keys on
// purpose: the phone resets a position near the end so it plays from the
// start next time, while this tab treats reaching the end as watched.
//
// State is keyed by the title's kind and normalised name, not by its folder,
// so a show filed under two folders (with and without a year) is one title
// here: one card, one state, played and deleted across both folders.

const (
	watchPosPrefix    = "watch.pos:"    // <cloudPath> -> "<pos>/<dur>" in milliseconds
	watchSeenPrefix   = "watch.seen:"   // <cloudPath> -> "1" once played to the end
	watchStatePrefix  = "watch.state:"  // "<kind>|<norm>" -> "watching" or "done"
	watchSeasonPrefix = "watch.season:" // "<kind>|<norm>/<n>" -> "done" for one season

	// watchDoneAt is how far into a file counts as watched (the same share of
	// the running time the phone's player uses).
	watchDoneAt = 95
)

// watchPosKey is the position of one file.
func watchPosKey(cloudPath string) string { return watchPosPrefix + cloudPath }

// watchSeenKey marks a file watched to the end.
func watchSeenKey(cloudPath string) string { return watchSeenPrefix + cloudPath }

// watchStateKey is the state of a title, by kind and normalised name.
func watchStateKey(kind, norm string) string { return watchStatePrefix + kind + "|" + norm }

// watchSeasonKey is the state of one season of a show.
func watchSeasonKey(kind, norm string, season int) string {
	return fmt.Sprintf("%s%s|%s/%d", watchSeasonPrefix, kind, norm, season)
}

// watchNormOf is the kind and normalised title name a library file or folder
// stands for: Movies/Archer (2009)/... -> show, "archer". False when the path
// isn't in the library's shape.
func (e *Engine) watchNormOf(path string) (kind, norm string, ok bool) {
	rel := strings.TrimPrefix(path, e.MediaRoot()+"/")
	parts := strings.Split(rel, "/")
	if len(parts) < 2 {
		return "", "", false
	}
	switch parts[0] {
	case "Movies":
		kind = "movie"
	case "Shows":
		kind = "show"
	default:
		return "", "", false
	}
	norm = media.Norm(media.Parse(parts[1]).Title)
	return kind, norm, norm != ""
}

// watchFolderOf is the title folder a library file belongs to:
// Movies/Up (2009) or Shows/Shameless (2011), false when the path isn't one.
func (e *Engine) watchFolderOf(cloudPath string) (string, bool) {
	rel := strings.TrimPrefix(cloudPath, e.MediaRoot()+"/")
	parts := strings.Split(rel, "/")
	if len(parts) < 2 {
		return "", false
	}
	if parts[0] != "Movies" && parts[0] != "Shows" {
		return "", false
	}
	return e.MediaRoot() + "/" + parts[0] + "/" + parts[1], true
}

// watchDisk is where a library file is on this device (its place in the
// backed-up library folder), "" when it isn't here. This is different from
// MediaLocal, which is where downloads are kept.
func (e *Engine) watchDisk(cloudPath string) string {
	it, err := e.st.ItemByPath(cloudPath)
	if err != nil {
		return ""
	}
	root, err := e.st.Root(it.RootID)
	if err != nil {
		return ""
	}
	p := filepath.Join(root.Path, filepath.FromSlash(it.Rel))
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// WatchTitles lists the library's titles with watched state and this-PC
// presence filled in. Titles filed under two folders (the same show with and
// without a year in the name) come out merged: one card, one state, and
// Folder plus Also cover every folder, for playing and deleting alike.
// Titles with no local files carry LocalSize 0; the page decides what to show.
func (e *Engine) WatchTitles() ([]LibTitle, error) {
	lib, err := e.Library()
	if err != nil {
		return nil, err
	}
	for i := range lib {
		t := &lib[i]
		kind, norm, ok := e.watchNormOf(t.Folder)
		if !ok {
			continue
		}
		t.State = e.migratedState(kind, norm, t.Folder)
		var fill func(f *LibFile)
		fill = func(f *LibFile) {
			if p := e.st.Get(watchPosKey(f.Path)); p != "" {
				fmt.Sscanf(p, "%d/%d", &f.Pos, &f.Dur)
			}
			f.Watched = e.st.Get(watchSeenKey(f.Path)) == "1"
			f.Disk = e.watchDisk(f.Path)
			if f.Disk != "" {
				t.LocalSize += f.Size
			}
		}
		for j := range t.Files {
			fill(&t.Files[j])
		}
		for si := range t.Seasons {
			sn := &t.Seasons[si]
			if t.State != "" {
				sn.State = e.migratedSeason(kind, norm, t.Folder, sn.Number)
			}
			for ei := range sn.Episodes {
				fill(&sn.Episodes[ei])
			}
		}
	}
	return e.mergeTitles(lib), nil
}

// migratedState reads a title's state from its norm key, migrating the
// folder-keyed state the first version of this tab wrote.
func (e *Engine) migratedState(kind, norm, folder string) string {
	key := watchStateKey(kind, norm)
	if v := e.st.Get(key); v != "" {
		return v
	}
	old := e.st.Get(watchStatePrefix + folder)
	if old == "" {
		return ""
	}
	if err := e.st.Set(key, old); err != nil {
		return old
	}
	_ = e.st.Delete(watchStatePrefix + folder)
	return old
}

// migratedSeason is migratedState for one season.
func (e *Engine) migratedSeason(kind, norm, folder string, season int) string {
	key := watchSeasonKey(kind, norm, season)
	if v := e.st.Get(key); v != "" {
		return v
	}
	old := e.st.Get(fmt.Sprintf("%s%s/%d", watchSeasonPrefix, folder, season))
	if old == "" {
		return ""
	}
	if err := e.st.Set(key, old); err != nil {
		return old
	}
	_ = e.st.Delete(fmt.Sprintf("%s%s/%d", watchSeasonPrefix, folder, season))
	return old
}

// stateRank orders states: done beats watching beats none.
func stateRank(s string) int {
	switch s {
	case "done":
		return 2
	case "watching":
		return 1
	}
	return 0
}

// mergeTitles folds titles that share a kind and normalised name into one.
// The card's Folder is the folder to lead with (the one with state, then the
// one with the most on this PC, then the one with a year); the rest go to
// Also. Their states move to the shared norm key.
func (e *Engine) mergeTitles(lib []LibTitle) []LibTitle {
	groups := map[string][]LibTitle{}
	var keys []string
	for _, t := range lib {
		kind, norm, ok := e.watchNormOf(t.Folder)
		if !ok {
			keys = append(keys, "\x00"+t.Folder) // keep odd paths as their own card
			groups["\x00"+t.Folder] = []LibTitle{t}
			continue
		}
		k := kind + "|" + norm
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], t)
	}
	out := make([]LibTitle, 0, len(keys))
	for _, k := range keys {
		ps := groups[k]
		if len(ps) == 1 {
			out = append(out, ps[0])
			continue
		}
		// lead with the folder that has state, then local bytes, then a year
		lead := 0
		for i := range ps {
			a, b := ps[i], ps[lead]
			switch {
			case stateRank(a.State) != stateRank(b.State):
				if stateRank(a.State) > stateRank(b.State) {
					lead = i
				}
			case a.LocalSize != b.LocalSize:
				if a.LocalSize > b.LocalSize {
					lead = i
				}
			case (a.Year != 0) != (b.Year != 0):
				if a.Year != 0 {
					lead = i
				}
			}
		}
		m := ps[lead]
		for _, p := range ps {
			if p.Folder == m.Folder {
				continue
			}
			m.Also = append(m.Also, p.Folder)
			m.Files = append(m.Files, p.Files...)
			m.Size += p.Size
			m.LocalSize += p.LocalSize
			if p.Newest > m.Newest {
				m.Newest = p.Newest
			}
			if m.Year == 0 {
				m.Year = p.Year
			}
			if stateRank(p.State) > stateRank(m.State) {
				m.State = p.State
			}
			for _, sn := range p.Seasons {
				mergeSeason(&m, sn)
			}
		}
		// the merged card keeps one state, under the shared norm key
		kind, norm, _ := e.watchNormOf(m.Folder)
		if kind != "" {
			if v := e.st.Get(watchStatePrefix + m.Folder); v != "" && v != m.State {
				// the lead folder's own state was outranked; drop it
				_ = e.st.Delete(watchStatePrefix + m.Folder)
			}
			if e.st.Get(watchStateKey(kind, norm)) != m.State {
				_ = e.st.Set(watchStateKey(kind, norm), m.State)
			}
			for _, p := range ps {
				if p.Folder == m.Folder || p.State == "" {
					continue
				}
				_ = e.st.Delete(watchStatePrefix + p.Folder)
				for _, sn := range p.Seasons {
					if sn.State != "" {
						_ = e.st.Delete(fmt.Sprintf("%s%s/Season %02d", watchSeasonPrefix, p.Folder, sn.Number))
					}
				}
			}
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
	})
	return out
}

// mergeSeason folds one season into a merged title, episode by episode.
func mergeSeason(m *LibTitle, sn LibSeason) {
	for i := range m.Seasons {
		if m.Seasons[i].Number == sn.Number {
			m.Seasons[i].Episodes = append(m.Seasons[i].Episodes, sn.Episodes...)
			if sn.State != "" && m.Seasons[i].State == "" {
				m.Seasons[i].State = sn.State
			}
			return
		}
	}
	m.Seasons = append(m.Seasons, sn)
}

// watchMinutesKey is how much was actually watched in a month ("2006-01"),
// counted from the progress the players report, for the stats strip.
func watchMinutesKey(month string) string { return "watch.minutes:" + month }

// WatchedMinutes is how long was watched in the current month, in
// milliseconds. It starts counting when this tab first shipped.
func (e *Engine) WatchedMinutes() int64 {
	ms, _ := strconv.ParseInt(e.st.Get(watchMinutesKey(time.Now().Format("2006-01"))), 10, 64)
	return ms
}

// addWatchedMinutes credits forward playback progress to the month.
func (e *Engine) addWatchedMinutes(delta int64) {
	if delta <= 0 {
		return
	}
	key := watchMinutesKey(time.Now().Format("2006-01"))
	ms, _ := strconv.ParseInt(e.st.Get(key), 10, 64)
	_ = e.st.Set(key, fmt.Sprintf("%d", ms+delta))
}

// WatchProgress remembers how far into a library file playback got, in
// milliseconds. Reaching watchDoneAt of the running time marks the file
// watched. The title's state becomes watching unless it is already done.
func (e *Engine) WatchProgress(cloudPath string, pos, dur int64) error {
	kind, norm, ok := e.watchNormOf(cloudPath)
	if !ok {
		return errors.New("that isn't in the library")
	}
	if pos < 0 || dur <= 0 {
		return errors.New("bad position")
	}
	// forward progress counts as watched time (a seek backwards doesn't)
	var old, oldDur int64
	if p := e.st.Get(watchPosKey(cloudPath)); p != "" {
		fmt.Sscanf(p, "%d/%d", &old, &oldDur)
	}
	if pos > old && pos <= dur {
		e.addWatchedMinutes(pos - old)
	}
	if pos >= dur*int64(watchDoneAt)/100 {
		if err := e.st.Set(watchSeenKey(cloudPath), "1"); err != nil {
			return err
		}
		pos = dur
	}
	if err := e.st.Set(watchPosKey(cloudPath), fmt.Sprintf("%d/%d", pos, dur)); err != nil {
		return err
	}
	if e.st.Get(watchStateKey(kind, norm)) == "" {
		return e.st.Set(watchStateKey(kind, norm), "watching")
	}
	return nil
}

// WatchSetSeen marks one file watched or not, by hand. Unwatching also
// forgets where playback left off, so it plays from the start next time.
func (e *Engine) WatchSetSeen(cloudPath string, seen bool) error {
	if _, _, ok := e.watchNormOf(cloudPath); !ok {
		return errors.New("that isn't in the library")
	}
	if seen {
		return e.st.Set(watchSeenKey(cloudPath), "1")
	}
	return e.st.Delete(watchSeenKey(cloudPath), watchPosKey(cloudPath))
}

// WatchSetSeasonSeen marks every episode of a season that the library has
// watched or not, by hand.
func (e *Engine) WatchSetSeasonSeen(folder string, season int, seen bool) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	lib, err := e.WatchTitles()
	if err != nil {
		return err
	}
	kind, norm, _ := e.watchNormOf(folder)
	for _, t := range lib {
		tk, tn, ok := e.watchNormOf(t.Folder)
		if !ok || tk != kind || tn != norm {
			continue
		}
		for _, sn := range t.Seasons {
			if sn.Number != season {
				continue
			}
			for _, f := range sn.Episodes {
				if err := e.WatchSetSeen(f.Path, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// WatchMarkSeen marks one file watched by hand.
func (e *Engine) WatchMarkSeen(cloudPath string) error { return e.WatchSetSeen(cloudPath, true) }

// WatchMarkDone marks a title watched, whether it was followed here or the
// owner finished it in another player. Deleting this device's copy is the web
// layer's job (FreeSpaceMany), so Telegram keeps everything.
func (e *Engine) WatchMarkDone(folder string) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	kind, norm, _ := e.watchNormOf(folder)
	return e.st.Set(watchStateKey(kind, norm), "done")
}

// WatchMarkSeasonDone marks one season of a show done. The show stays
// watching until the whole show is marked done.
func (e *Engine) WatchMarkSeasonDone(folder string, season int) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	if season <= 0 {
		return errors.New("bad season")
	}
	kind, norm, _ := e.watchNormOf(folder)
	if e.st.Get(watchStateKey(kind, norm)) == "" {
		if err := e.st.Set(watchStateKey(kind, norm), "watching"); err != nil {
			return err
		}
	}
	return e.st.Set(watchSeasonKey(kind, norm, season), "done")
}

// checkWatchFolder insists on the library's Movies/Shows shapes.
func (e *Engine) checkWatchFolder(folder string) error {
	if _, _, ok := e.watchNormOf(folder); !ok {
		return errors.New("that isn't a library title")
	}
	return nil
}

// WatchFolders returns every folder a merged title lives in, lead first.
func (t LibTitle) WatchFolders() []string {
	return append([]string{t.Folder}, t.Also...)
}

// WatchForget clears a title's watched state (its per-file and per-season
// keys stay, but they only show inside a watched title, so the title leaves
// the list entirely).
func (e *Engine) WatchForget(folder string) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	lib, err := e.WatchTitles()
	if err != nil {
		return err
	}
	for _, t := range lib {
		if t.Folder != folder {
			continue
		}
		kind, norm, _ := e.watchNormOf(folder)
		keys := []string{watchStateKey(kind, norm)}
		for _, sn := range t.Seasons {
			keys = append(keys, watchSeasonKey(kind, norm, sn.Number))
		}
		return e.st.Delete(keys...)
	}
	return nil
}

// WatchInLibrary says whether a path is inside the library's Movies/Shows
// shape (the web layer uses it to check scopes it is handed).
func (e *Engine) WatchInLibrary(path string) bool {
	_, _, ok := e.watchNormOf(path)
	return ok
}
