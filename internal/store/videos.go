package store

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"
)

// VideoDays is how long a finished video job is remembered. The video itself
// stays with the member that made it, which may delete it much sooner.
const VideoDays = 30

// Video is a job to make a video. It is written down before a member is asked,
// so that a crash can't make the router forget a job that costs money.
type Video struct {
	ID    string `json:"id"`
	KeyID string `json:"key_id"`
	// Once stands for the agent's Idempotency-Key, Print for what it asked. The
	// request itself is not kept.
	Once  string    `json:"once"`
	Print string    `json:"print"`
	At    time.Time `json:"at"`

	Model    string `json:"model"` // the logical one
	Service  string `json:"service"`
	Session  string `json:"session"`
	Request  string `json:"request"` // its ID in the log
	Endpoint string `json:"endpoint"`
	Member   string `json:"member"`
	Name     string `json:"name"`   // of the endpoint
	Native   string `json:"native"` // the member's name for the model
	Remote   string `json:"remote"` // the member's ID for the job

	State    string    `json:"state"` // empty until a member has taken it
	Progress int       `json:"progress"`
	Asked    int       `json:"asked"` // seconds
	Seconds  float64   `json:"seconds"`
	Size     string    `json:"size"`
	From     string    `json:"from"` // the video that it was made from
	Ended    time.Time `json:"ended,omitzero"`
	Expires  int64     `json:"expires"`
	Cost     float64   `json:"cost"`
	Code     string    `json:"code"` // why there is no video
	Message  string    `json:"message"`
	Heard    time.Time `json:"heard,omitzero"` // when the member last answered
	Deleted  bool      `json:"deleted"`
}

func (v *Video) row(s *Store) ([]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	ended := int64(0)
	if !v.Ended.IsZero() {
		ended = v.Ended.UnixMilli()
	}
	return []any{v.ID, v.KeyID, v.Once, v.Print, v.At.UnixMilli(), ended, v.Deleted, s.Box.Seal("video "+v.ID, b)}, nil
}

// AddVideo writes down a new job. If the same API key has used its
// Idempotency-Key before, it returns that job instead.
func (s *Store) AddVideo(v *Video) (other *Video, err error) {
	row, err := v.row(s)
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`INSERT INTO videos VALUES (?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, row...)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); n > 0 || err != nil {
		return nil, err
	}
	other, err = s.video(`key_id=? AND once=?`, v.KeyID, v.Once)
	if err == nil && other == nil {
		err = errors.New("the job could not be stored")
	}
	return other, err
}

// SaveVideo updates a job.
func (s *Store) SaveVideo(v *Video) error {
	row, err := v.row(s)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO videos VALUES (?,?,?,?,?,?,?,?)`, row...)
	return err
}

// RemoveVideo forgets a job that no member has taken.
func (s *Store) RemoveVideo(id string) error {
	_, err := s.db.Exec(`DELETE FROM videos WHERE id=?`, id)
	return err
}

// Video returns a job of an API key, or nil.
func (s *Store) Video(id, keyID string) (*Video, error) {
	return s.video(`id=? AND key_id=? AND deleted=0`, id, keyID)
}

// VideoOnce finds the job that was made with an Idempotency-Key.
func (s *Store) VideoOnce(keyID, once string) (*Video, error) {
	return s.video(`key_id=? AND once=?`, keyID, once)
}

// VideoLike finds the latest job since a time that was asked for in the same
// words.
func (s *Store) VideoLike(keyID, print string, since time.Time) (*Video, error) {
	return s.video(`key_id=? AND print=? AND at>=? AND deleted=0 ORDER BY at DESC`, keyID, print, since.UnixMilli())
}

func (s *Store) video(where string, args ...any) (*Video, error) {
	l, err := s.videos(where+` LIMIT 1`, args...)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	return l[0], nil
}

// Videos lists the jobs of an API key, the newest first or the oldest, from the
// one after a given job.
func (s *Store) Videos(keyID, after string, limit int, oldest bool) ([]*Video, error) {
	where, order, args := `key_id=? AND deleted=0`, ` ORDER BY at DESC, id DESC`, []any{keyID}
	if after != "" {
		sign := "<"
		if oldest {
			sign = ">"
		}
		where += ` AND (at, id) ` + sign + ` (SELECT at, id FROM videos WHERE id=? AND key_id=?)`
		args = append(args, after, keyID)
	}
	if oldest {
		order = ` ORDER BY at, id`
	}
	return s.videos(where+order+` LIMIT ?`, append(args, limit)...)
}

// UnfinishedVideos lists every job that was still running when it was last
// saved.
func (s *Store) UnfinishedVideos() ([]*Video, error) { return s.videos(`ended=0 ORDER BY at, id`) }

func (s *Store) videos(where string, args ...any) ([]*Video, error) {
	rows, err := s.db.Query(`SELECT id, body FROM videos WHERE `+where, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Video{}
	for rows.Next() {
		var id string
		var sealed []byte
		if err := rows.Scan(&id, &sealed); err != nil {
			return nil, err
		}
		b, err := s.Box.Open("video "+id, sealed)
		if err != nil {
			return nil, err
		}
		v := &Video{}
		if err := json.Unmarshal(b, v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
