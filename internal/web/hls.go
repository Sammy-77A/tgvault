package web

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Sammy-77A/tgvault/internal/media"
	"github.com/Sammy-77A/tgvault/internal/tgclient"
)

// HLS streaming for files the browser can't play as they are. The playlist
// is a plain VOD list built from ffprobe's true duration, so the player
// knows the real length from the start; every segment is produced by ffmpeg
// on demand, starting at the segment's own offset, and cached under the
// data dir until the size cap pushes the oldest files out.

const (
	hlsSegmentSeconds = 10.0
	hlsCacheLimit     = int64(1) << 30 // keep at most 1 GB of segments on disk
)

// hlsDir is where a file's segments live (keyed by the play link, which is
// per file and stops working after a few hours anyway).
func (s *Server) hlsDir(key string) string {
	return filepath.Join(s.eng.DataDir(), "hls", key)
}

// watchHLS dispatches between a file's playlist and its segments.
func (s *Server) watchHLS(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/index.m3u8") {
		s.watchHLSPlaylist(w, r)
		return
	}
	s.watchHLSSegment(w, r)
}

// watchHLSPlaylist answers the media playlist: the whole file as fixed-length
// segments. The durations come from ffprobe, so the player's timeline is the
// real one and seeking is native.
func (s *Server) watchHLSPlaylist(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/api/watch/hls/")
	key = strings.TrimSuffix(key, "/index.m3u8")
	k, ok := s.plays.get(key)
	if !ok || k.local == "" {
		http.Error(w, "this link has expired", http.StatusNotFound)
		return
	}
	dur := s.playDuration(k.local)
	if dur <= 0 {
		http.Error(w, "the file's length could not be read", http.StatusNotFound)
		return
	}
	count := int(math.Ceil(dur / hlsSegmentSeconds))
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n",
		int(math.Ceil(hlsSegmentSeconds)))
	for i := 0; i < count; i++ {
		start := float64(i) * hlsSegmentSeconds
		end := math.Min(start+hlsSegmentSeconds, dur)
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nseg-%d.ts\n", end-start, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl")
	h.Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, b.String())
}

// watchHLSSegment produces one segment with ffmpeg, starting at the
// segment's own offset in the file, and streams it while caching a copy on
// disk (the next visit to that spot plays from the cache).
func (s *Server) watchHLSSegment(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/watch/hls/")
	parts := strings.SplitN(strings.TrimSuffix(rest, ".ts"), "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[1], "seg-") {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	key, idx := parts[0], parts[1]
	k, ok := s.plays.get(key)
	if !ok || k.local == "" {
		http.Error(w, "this link has expired", http.StatusNotFound)
		return
	}
	n, err := strconv.Atoi(strings.TrimPrefix(idx, "seg-"))
	if err != nil || n < 0 {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	dir := s.hlsDir(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		http.Error(w, tgclient.Friendly(err), 500)
		return
	}
	seg := filepath.Join(dir, idx+".ts")
	if st, err := os.Stat(seg); err == nil && st.Size() > 0 {
		s.serveSegmentFile(w, seg)
		return
	}
	ff := s.ffmpegPath()
	if ff == "" {
		http.Error(w, "transcoding needs ffmpeg", http.StatusServiceUnavailable)
		return
	}
	video, audio := media.ProbeVideo(k.local)
	start := fmt.Sprintf("%f", float64(n)*hlsSegmentSeconds)
	// exactly segment-length: an overlap would accumulate timestamp drift
	// across segments and stretch the player's timeline
	length := fmt.Sprintf("%f", hlsSegmentSeconds)

	args := []string{"-v", "error", "-ss", start, "-i", k.local, "-t", length, "-map", "0:v:0"}
	if audio != "" {
		args = append(args, "-map", "0:a:0")
	} else {
		args = append(args, "-an")
	}
	if media.IsVideoCodecPlayable(video) {
		args = append(args, "-c:v", "copy")
	} else {
		switch s.hwEncoder() {
		case "nvenc":
			args = append(args, "-c:v", "h264_nvenc", "-preset", "p4", "-rc", "vbr", "-cq", "26")
		case "qsv":
			args = append(args, "-c:v", "h264_qsv", "-global_quality", "26")
		case "amf":
			args = append(args, "-c:v", "h264_amf", "-quality", "speed", "-qp_i", "26", "-qp_p", "26")
		default:
			args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
				// pix_fmt yuv420p: sources are often 10-bit (x265), and
				// browsers can't decode High10 H.264
				"-pix_fmt", "yuv420p")
		}
	}
	if audio != "" && !media.IsAudioCodecPlayable(audio) {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	} else if audio != "" {
		args = append(args, "-c:a", "copy")
	}
	args = append(args, "-f", "mpegts", pipeTarget)

	cmd := exec.Command(ff, args...)
	hideConsole(cmd)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, tgclient.Friendly(err), 500)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, tgclient.Friendly(err), 500)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "video/mp2t")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	// stream to the page and cache a copy at once - but only a complete,
	// successful encode lands in the cache: the page aborts buffer-ahead
	// requests when it seeks, and a partial segment served later would be
	// a corrupted one
	tmp, terr := os.CreateTemp(dir, idx+".part")
	if terr != nil {
		_, _ = io.Copy(w, pipe)
		_ = cmd.Wait()
		s.trimHLSCache()
		return
	}
	copyErr := copyAndClose(w, io.TeeReader(pipe, tmp), tmp)
	waitErr := cmd.Wait()
	if copyErr == nil && waitErr == nil {
		_ = os.Rename(tmp.Name(), seg)
		s.trimHLSCache()
	} else {
		_ = os.Remove(tmp.Name())
	}
}

// serveSegmentFile answers a cached segment.
func (s *Server) serveSegmentFile(w http.ResponseWriter, path string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "segment gone", http.StatusNotFound)
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "video/mp2t")
	h.Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}

// copyAndClose streams to the page while writing the disk copy.
func copyAndClose(w io.Writer, r io.Reader, tmp *os.File) error {
	_, copyErr := io.Copy(w, r)
	if err := tmp.Close(); err != nil && copyErr == nil {
		copyErr = err
	}
	return copyErr
}

// watchHLSStop throws away a file's cached segments and stops any segment
// encode still running for it; the page calls it when the player closes.
func (s *Server) watchHLSStop(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if err := readJSON(r, &body); err != nil || body.Key == "" {
		fail(w, 400, "bad request")
		return
	}
	if stop, loaded := s.transcodes.LoadAndDelete("hls:" + body.Key); loaded {
		if kill, ok := stop.(func()); ok && kill != nil {
			kill()
		}
	}
	_ = os.RemoveAll(s.hlsDir(body.Key))
	writeJSON(w, map[string]any{"ok": true})
}

// trimHLSCache keeps the segment cache under its size limit, dropping the
// least recently touched files first.
func (s *Server) trimHLSCache() {
	root := filepath.Join(s.eng.DataDir(), "hls")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type file struct {
		path  string
		size  int64
		atime int64
	}
	var all []file
	var total int64
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				all = append(all, file{p, info.Size(), info.ModTime().Unix()})
				total += info.Size()
			}
			return nil
		})
	}
	if total <= hlsCacheLimit {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].atime < all[j].atime })
	for _, f := range all {
		if total <= hlsCacheLimit {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
	// drop directories left empty
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if empty, _ := dirIsEmpty(dir); empty {
			_ = os.RemoveAll(dir)
		}
	}
}

func dirIsEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

// hwEncoder names the hardware H.264 encoder ffmpeg can actually use, "" for
// software encoding. The answer is remembered per ffmpeg binary.
func (s *Server) hwEncoder() string {
	ff := s.ffmpegPath()
	if ff == "" {
		return ""
	}
	stamp := fileStamp(ff)
	if v := s.st.Get("mb.hwenc"); v != "" {
		parts := strings.SplitN(v, "|", 2)
		if len(parts) == 2 && parts[1] == stamp {
			return parts[0]
		}
	}
	cmd := exec.Command(ff, "-hide_banner", "-encoders")
	hideConsole(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "h264_") {
		_ = s.st.Set("mb.hwenc", "|"+stamp)
		return ""
	}
	text := string(out)
	for _, candidate := range []struct{ name, enc string }{
		{"nvenc", "h264_nvenc"},
		{"qsv", "h264_qsv"},
		{"amf", "h264_amf"},
	} {
		if !strings.Contains(text, candidate.enc) {
			continue
		}
		// being listed doesn't mean it works: try a one-frame encode
		test := exec.Command(ff, "-v", "error", "-f", "lavfi",
			"-i", "color=c=black:s=64x64:d=0.1", "-c:v", candidate.enc, "-f", "null", "-")
		hideConsole(test)
		if test.Run() == nil {
			_ = s.st.Set("mb.hwenc", candidate.name+"|"+stamp)
			return candidate.name
		}
	}
	_ = s.st.Set("mb.hwenc", "|"+stamp)
	return ""
}

// pipeTarget is where the transcoder writes: the page reads the pipe.
const pipeTarget = "pipe:1"
