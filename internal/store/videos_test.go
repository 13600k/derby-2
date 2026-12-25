package store

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestVideos(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	at := time.Now().UTC().Truncate(time.Millisecond)
	add := func(id, key, once, print string, age time.Duration) (*Video, error) {
		return s.AddVideo(&Video{ID: id, KeyID: key, Once: once, Print: print, At: at.Add(-age), Model: "film", State: "starting", Remote: "their-id"})
	}
	for i, x := range [][3]string{{"v1", "k1", ""}, {"v2", "k1", "once"}, {"v3", "k2", "once"}, {"v4", "k1", ""}} {
		if other, err := add(x[0], x[1], x[2], "p"+x[0], time.Duration(10-i)*time.Minute); err != nil || other != nil {
			t.Fatalf("%s: %v %v", x[0], other, err)
		}
	}
	// The same Idempotency-Key finds the job that is there, but only that of the same API key.
	if other, err := add("v5", "k1", "once", "x", 0); err != nil || other == nil || other.ID != "v2" || other.Print != "pv2" {
		t.Errorf("got %+v, %v", other, err)
	}
	if v, err := s.VideoLike("k1", "pv1", at.Add(-time.Hour)); err != nil || v == nil || v.ID != "v1" {
		t.Errorf("got %+v, %v", v, err)
	}
	for _, x := range []struct {
		key, print string
		since      time.Time
	}{{"k2", "pv1", at.Add(-time.Hour)}, {"k1", "pv1", at.Add(-time.Minute)}, {"k1", "other", at.Add(-time.Hour)}} {
		if v, err := s.VideoLike(x.key, x.print, x.since); err != nil || v != nil {
			t.Errorf("%+v found %+v, %v", x, v, err)
		}
	}
	if v, err := s.Video("v1", "k1"); err != nil || v == nil || v.Model != "film" || !v.At.Equal(at.Add(-10*time.Minute)) {
		t.Errorf("got %+v, %v", v, err)
	}
	if v, err := s.Video("v1", "k2"); err != nil || v != nil {
		t.Errorf("another key sees %+v, %v", v, err)
	}
	ids := func(l []*Video, err error) (out string) {
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range l {
			out += v.ID + " "
		}
		return out
	}
	for _, x := range []struct {
		after string
		n     int
		asc   bool
		want  string
	}{{"", 10, false, "v4 v2 v1 "}, {"", 2, false, "v4 v2 "}, {"v2", 10, false, "v1 "}, {"", 2, true, "v1 v2 "}, {"v1", 1, true, "v2 "}, {"v3", 10, false, ""}} {
		if got := ids(s.Videos("k1", x.after, x.n, x.asc)); got != x.want {
			t.Errorf("%+v: %s", x, got)
		}
	}
	if got := ids(s.UnfinishedVideos()); got != "v1 v2 v3 v4 " {
		t.Errorf("unfinished: %s", got)
	}

	v, _ := s.Video("v1", "k1")
	v.State, v.Ended = "completed", at
	hidden, _ := s.Video("v4", "k1")
	hidden.Deleted = true
	if err := errors.Join(s.SaveVideo(v), s.SaveVideo(hidden), s.RemoveVideo("v2")); err != nil {
		t.Fatal(err)
	}
	if got := ids(s.UnfinishedVideos()); got != "v3 v4 " { // a deleted one still runs
		t.Errorf("unfinished: %s", got)
	}
	if got := ids(s.Videos("k1", "", 10, false)); got != "v1 " {
		t.Errorf("listed: %s", got)
	}
	if v, _ := s.Video("v4", "k1"); v != nil {
		t.Error("a deleted video is still there")
	}
	if other, err := add("v6", "k1", "once", "x", 0); err != nil || other != nil {
		t.Errorf("a removed job still holds its key: %v %v", other, err)
	}

	// Only finished ones are cleared away.
	v.Ended = at.AddDate(0, 0, -VideoDays-1)
	old := &Video{ID: "v7", KeyID: "k1", At: at.AddDate(0, -3, 0), State: "in_progress"}
	if _, err := s.AddVideo(old); errors.Join(err, s.SaveVideo(v), s.Prune()) != nil {
		t.Fatal(err)
	}
	if got := ids(s.Videos("k1", "", 10, true)); got != "v7 v6 " {
		t.Errorf("left: %s", got)
	}

	var body []byte
	if err := s.db.QueryRow(`SELECT body FROM videos WHERE id='v6'`).Scan(&body); err != nil || bytes.Contains(body, []byte("their-id")) {
		t.Errorf("the job is stored in the clear: %q %v", body, err)
	}
}
