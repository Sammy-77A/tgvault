package media

import (
	"encoding/binary"
	"io"
	"os"
	"strings"
)

// Probe reads a video file's container headers and names its video and audio
// codecs, so the app can tell whether a browser can play the file directly.
// It only reads the first few megabytes. The names it returns are the plain
// ones ("H.264", "HEVC", "AAC", "AC-3", ...), or "" when a track type is
// missing or unknown.

// ProbeVideo names a file's video and audio codecs.
func ProbeVideo(path string) (video, audio string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	var head [12]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return "", ""
	}
	switch {
	case string(head[4:8]) == "ftyp":
		return probeMP4(f)
	case string(head[:4]) == "\x1aE\xdf\xa3":
		return probeMKVFull(f)
	}
	return "", ""
}

// probeMP4 walks the box tree to the sample descriptions.
func probeMP4(f *os.File) (video, audio string) {
	st, err := f.Stat()
	if err != nil {
		return "", ""
	}
	var codecs []string
	mp4Walk(f, 0, st.Size(), 0, &codecs)
	for _, c := range codecs {
		name := mp4Name(c)
		if name == "" {
			continue
		}
		if IsAudioCodec(name) {
			if audio == "" {
				audio = name
			}
		} else if video == "" {
			video = name
		}
	}
	return video, audio
}

func mp4Walk(r io.ReaderAt, off, end int64, depth int, out *[]string) {
	if depth > 8 || off >= end {
		return
	}
	var head [16]byte
	for off+8 <= end {
		if _, err := r.ReadAt(head[:8], off); err != nil {
			return
		}
		size := int64(binary.BigEndian.Uint32(head[:4]))
		typ := string(head[4:8])
		body := off + 8
		if size == 1 {
			if _, err := r.ReadAt(head[:8], off+8); err != nil {
				return
			}
			size = int64(binary.BigEndian.Uint64(head[:8]))
			body += 8
		} else if size == 0 {
			size = end - off
		}
		if size < 8 || body > end {
			return
		}
		if typ == "stsd" {
			var buf [8]byte
			if _, err := r.ReadAt(buf[:], body+4); err != nil {
				return
			}
			n := int(binary.BigEndian.Uint32(buf[:4]))
			p := body + 8
			for i := 0; i < n && p+8 <= end; i++ {
				if _, err := r.ReadAt(head[:8], p); err != nil {
					return
				}
				sz := int64(binary.BigEndian.Uint32(head[:4]))
				if sz < 8 {
					break
				}
				*out = append(*out, strings.TrimSpace(string(head[4:8])))
				p += sz
			}
			return
		}
		switch typ {
		case "moov", "trak", "mdia", "minf", "stbl":
			mp4Walk(r, body, off+size, depth+1, out)
		}
		off += size
	}
}

func mp4Name(fourcc string) string {
	switch {
	case strings.HasPrefix(fourcc, "avc"):
		return "H.264"
	case strings.HasPrefix(fourcc, "hev"), strings.HasPrefix(fourcc, "hvc"):
		return "HEVC"
	case strings.HasPrefix(fourcc, "av01"):
		return "AV1"
	case strings.HasPrefix(fourcc, "vp0"):
		return "VP" + string(fourcc[3])
	case fourcc == "mp4v":
		return "MPEG-4 ASP"
	case fourcc == "mp4a":
		return "AAC"
	case fourcc == "ac-3":
		return "AC-3"
	case fourcc == "ec-3":
		return "E-AC-3"
	case fourcc == "fLaC":
		return "FLAC"
	}
	return ""
}

// mkvAudioIDs are the audio CodecIDs a file may carry, with plain names.
var mkvAudioIDs = map[string]string{
	"A_AAC": "AAC", "A_AC3": "AC-3", "A_EAC3": "E-AC-3", "A_DTS": "DTS",
	"A_OPUS": "Opus", "A_FLAC": "FLAC", "A_MPEG/L3": "MP3",
}

// probeMKVFull names both tracks: the video CodecID and, when present, the
// audio one (the audio CodecID sits later in the track entries, so it needs
// the same scan with a separate result).
func probeMKVFull(f *os.File) (video, audio string) {
	buf := make([]byte, 16<<20)
	n, _ := io.ReadFull(f, buf)
	text := string(buf[:max(n, 0)])
	for id, name := range map[string]string{
		"V_MPEG4/ISO/AVC": "H.264", "V_MPEG4/ISO/ASP": "MPEG-4 ASP",
		"V_MPEGH/ISO/HEVC": "HEVC", "V_VP9": "VP9", "V_VP8": "VP8",
		"V_AV1": "AV1", "V_MPEG2": "MPEG-2",
	} {
		if strings.Contains(text, id) {
			video = name
			break
		}
	}
	for id, name := range mkvAudioIDs {
		if strings.Contains(text, id) {
			audio = name
			break
		}
	}
	return video, audio
}

// IsVideoCodecPlayable says whether a browser plays this video codec.
func IsVideoCodecPlayable(name string) bool {
	switch name {
	case "H.264", "VP9", "VP8", "AV1":
		return true
	}
	return false
}

// IsAudioCodecPlayable says whether a browser plays this audio codec.
func IsAudioCodecPlayable(name string) bool {
	switch name {
	case "AAC", "MP3", "Opus", "Vorbis", "FLAC":
		return true
	}
	return false
}

// IsAudioCodec says whether the name is an audio codec at all.
func IsAudioCodec(name string) bool {
	switch name {
	case "AAC", "AC-3", "E-AC-3", "DTS", "Opus", "FLAC", "MP3", "Vorbis", "PCM", "MP2", "TrueHD":
		return true
	}
	return false
}
