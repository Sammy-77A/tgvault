package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The Watched tab: movies and shows of the library that are on this PC, with
// how far the owner has got in them. The PC app starts VLC itself (the web
// layer), and VLC's playback position arrives here through WatchProgress.
//
// All state lives in the settings store under watch.* keys, so nothing in the
// backup logic changes. The keys are separate from the phone's mb.pos keys on
// purpose: the phone resets a position near the end so it plays from the
// start next time, while this tab treats reaching the end as watched.

const (
	watchPosPrefix    = "watch.pos:"    // <cloudPath> -> "<pos>/<dur>" in milliseconds
	watchSeenPrefix   = "watch.seen:"   // <cloudPath> -> "1" once played to the end
	watchStatePrefix  = "watch.state:"  // <title folder> -> "watching" or "done"
	watchSeasonPrefix = "watch.season:" // <title folder>/<n> -> "done" for one season

	// watchDoneAt is how far into a file counts as watched (the same share of
	// the running time the phone's player uses).
	watchDoneAt = 95
)

// watchPosKey is the position of one file.
func watchPosKey(cloudPath string) string { return watchPosPrefix + cloudPath }

// watchSeenKey marks a file watched to the end.
func watchSeenKey(cloudPath string) string { return watchSeenPrefix + cloudPath }

// watchStateKey is the state of a title (one folder).
func watchStateKey(folder string) string { return watchStatePrefix + folder }

// watchSeasonKey is the state of one season of a show.
func watchSeasonKey(folder string, season int) string {
	return fmt.Sprintf("%s%s/%d", watchSeasonPrefix, folder, season)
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
// presence filled in. Titles with no local files carry LocalSize 0; the page
// decides what to show.
func (e *Engine) WatchTitles() ([]LibTitle, error) {
	lib, err := e.Library()
	if err != nil {
		return nil, err
	}
	for i := range lib {
		t := &lib[i]
		t.State = e.st.Get(watchStateKey(t.Folder))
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
				sn.State = e.st.Get(watchSeasonKey(t.Folder, sn.Number))
			}
			for ei := range sn.Episodes {
				fill(&sn.Episodes[ei])
			}
		}
	}
	return lib, nil
}

// WatchProgress remembers how far into a library file playback got, in
// milliseconds. Reaching watchDoneAt of the running time marks the file
// watched. The title's state becomes watching unless it is already done.
func (e *Engine) WatchProgress(cloudPath string, pos, dur int64) error {
	folder, ok := e.watchFolderOf(cloudPath)
	if !ok {
		return errors.New("that isn't in the library")
	}
	if pos < 0 || dur <= 0 {
		return errors.New("bad position")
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
	if e.st.Get(watchStateKey(folder)) == "" {
		return e.st.Set(watchStateKey(folder), "watching")
	}
	return nil
}

// WatchMarkSeen marks one file watched by hand.
func (e *Engine) WatchMarkSeen(cloudPath string) error {
	if _, ok := e.watchFolderOf(cloudPath); !ok {
		return errors.New("that isn't in the library")
	}
	return e.st.Set(watchSeenKey(cloudPath), "1")
}

// WatchMarkDone marks a title watched, whether it was followed here or the
// owner finished it in another player. Deleting this device's copy is the web
// layer's job (FreeSpaceMany), so Telegram keeps everything.
func (e *Engine) WatchMarkDone(folder string) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	return e.st.Set(watchStateKey(folder), "done")
}

// WatchMarkSeasonDone marks one season of a watched show done. The show stays
// watching until the whole show is marked done.
func (e *Engine) WatchMarkSeasonDone(folder string, season int) error {
	if err := e.checkWatchFolder(folder); err != nil {
		return err
	}
	if season <= 0 {
		return errors.New("bad season")
	}
	if e.st.Get(watchStateKey(folder)) == "" {
		if err := e.st.Set(watchStateKey(folder), "watching"); err != nil {
			return err
		}
	}
	return e.st.Set(watchSeasonKey(folder, season), "done")
}

// checkWatchFolder insists on the library's Movies/Shows shapes.
func (e *Engine) checkWatchFolder(folder string) error {
	rel := strings.TrimPrefix(folder, e.MediaRoot()+"/")
	parts := strings.Split(rel, "/")
	if len(parts) != 2 || (parts[0] != "Movies" && parts[0] != "Shows") || parts[1] == "" {
		return errors.New("that isn't a library title")
	}
	return nil
}

// WatchForget clears a title's watched state (its per-file and per-season
// keys stay, but they only show inside a watched title, so the title leaves
// the list entirely).
func (e *Engine) WatchForget(folder string) error {
	return e.st.Delete(watchStateKey(folder))
}
