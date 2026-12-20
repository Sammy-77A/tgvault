package media

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// sampleMP4 builds a tiny MP4: ftyp + moov/trak/mdia/minf/stbl/stsd with the
// given sample-entry fourccs.
func sampleMP4(t *testing.T, codecs ...string) string {
	t.Helper()
	stsd := []byte{0, 0, 0, 0}
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], uint32(len(codecs)))
	stsd = append(stsd, count[:]...)
	for _, c := range codecs {
		entry := make([]byte, 8)
		binary.BigEndian.PutUint32(entry[:4], 8)
		copy(entry[4:8], c)
		stsd = append(stsd, entry...)
	}
	box := func(typ string, body []byte) []byte {
		b := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(b[:4], uint32(8+len(body)))
		copy(b[4:8], typ)
		copy(b[8:], body)
		return b
	}
	stsdBox := box("stsd", stsd)
	stbl := box("stbl", stsdBox)
	minf := box("minf", stbl)
	mdia := box("mdia", minf)
	trak := box("trak", mdia)
	moov := box("moov", trak)
	ftyp := box("ftyp", []byte("isom"))
	p := filepath.Join(t.TempDir(), "sample.mp4")
	if err := os.WriteFile(p, append(ftyp, moov...), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sampleMKV(t *testing.T, codecIDs ...string) string {
	t.Helper()
	var b []byte
	b = append(b, 0x1a, 0x45, 0xdf, 0xa3) // EBML magic
	for _, id := range codecIDs {
		b = append(b, []byte("\x00CodecID\x00"+id+"\x00")...)
	}
	p := filepath.Join(t.TempDir(), "sample.mkv")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeVideo(t *testing.T) {
	cases := []struct {
		path         string
		video, audio string
	}{
		{sampleMP4(t, "avc1.640028", "mp4a.40.2"), "H.264", "AAC"},
		{sampleMP4(t, "hvc1.1.6.L93.B0", "mp4a.40.2"), "HEVC", "AAC"},
		{sampleMP4(t, "avc1.640028", "ac-3"), "H.264", "AC-3"},
		{sampleMKV(t, "V_MPEGH/ISO/HEVC", "A_AAC"), "HEVC", "AAC"},
		{sampleMKV(t, "V_MPEG4/ISO/AVC", "A_DTS"), "H.264", "DTS"},
		{sampleMKV(t, "V_MPEG4/ISO/AVC"), "H.264", ""},
	}
	for _, c := range cases {
		v, a := ProbeVideo(c.path)
		if v != c.video || a != c.audio {
			t.Errorf("%s: got %q/%q, want %q/%q", filepath.Base(c.path), v, a, c.video, c.audio)
		}
	}
	if v, a := ProbeVideo(filepath.Join(t.TempDir(), "missing.mp4")); v != "" || a != "" {
		t.Errorf("missing file: %q/%q", v, a)
	}
}
