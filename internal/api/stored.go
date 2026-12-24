package api

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// kept is a stored reply of the Responses API. Input holds the whole
// conversation up to it, so any member can continue from here.
type kept struct {
	Input    []jsontext.Value `json:"input"`
	Response jsontext.Value   `json:"response"`
}

var lenient = jsontext.AllowInvalidUTF8(true)

// items returns a request's input as a list.
func items(input jsontext.Value) ([]jsontext.Value, error) {
	if len(input) == 0 {
		return nil, nil
	}
	if input.Kind() == '"' {
		msg, err := json.Marshal(map[string]any{"type": "message", "role": "user", "content": input}, json.Deterministic(true), lenient)
		return []jsontext.Value{msg}, err
	}
	var out []jsontext.Value
	return out, json.Unmarshal(input, &out, lenient)
}

// resume rewrites a Responses request so that nothing in it depends on what a
// provider stored. keep reports whether the reply should be stored here.
func (s *Server) resume(cfg *store.Config, k *store.APIKey, r *dialect.Request, raw []byte) (out []byte, keep bool, fail *dialect.APIError) {
	if len(r.Needs) > 0 {
		return raw, false, nil // such requests live on the provider's side
	}
	wants := r.Store == nil || *r.Store
	if !wants && r.PreviousID == "" {
		return raw, false, nil
	}
	var top struct {
		Input   jsontext.Value `json:"input"`
		Include []string       `json:"include"`
	}
	if err := json.Unmarshal(raw, &top, lenient); err != nil {
		return nil, false, invalid("The request body is not valid: " + err.Error())
	}
	set, drop := map[string]any{"store": false}, []string(nil)
	if r.PreviousID != "" {
		lost := &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: "previous_response_not_found", Param: "previous_response_id",
			Message: "Previous response with id '" + clip(r.PreviousID) + "' not found."}
		b, err := s.Store.Reply(r.PreviousID, k.ID)
		if err != nil {
			slog.Error("a stored reply could not be read", "error", err)
			lost.Class, lost.Status, lost.Message = dialect.Server, 500, "The stored reply could not be read."
			return nil, false, lost
		}
		var old kept
		if b == nil || json.Unmarshal(b, &old, lenient) != nil {
			return nil, false, lost
		}
		var reply struct {
			Output []jsontext.Value `json:"output"`
		}
		if err := json.Unmarshal(old.Response, &reply, lenient); err != nil {
			return nil, false, lost
		}
		more, err := items(top.Input)
		if err != nil {
			return nil, false, invalid("The input is not valid.")
		}
		set["input"], drop = slices.Concat(old.Input, reply.Output, more), []string{"previous_response_id"}
	}
	// Without storage at the provider, reasoning only survives if it is sent
	// back and forth.
	if name := "reasoning.encrypted_content"; !slices.Contains(top.Include, name) {
		set["include"] = append(top.Include, name)
	}
	out, err := dialect.EditTop(raw, set, drop)
	if err != nil {
		return nil, false, invalid("The request body is not valid: " + err.Error())
	}
	return out, wants && cfg.Settings.StoreReplies && cfg.Settings.ReplyDays > 0, nil
}

// save stores a reply. A failure is logged, not shown: the agent has its answer.
func (s *Server) save(cfg *store.Config, k *store.APIKey, request, response []byte) {
	var top struct {
		Input jsontext.Value `json:"input"`
	}
	var id struct {
		ID string `json:"id"`
	}
	err := json.Unmarshal(request, &top, lenient)
	if err == nil {
		err = json.Unmarshal(response, &id, lenient)
	}
	var in []jsontext.Value
	if err == nil {
		in, err = items(top.Input)
	}
	var b []byte
	if err == nil {
		b, err = json.Marshal(kept{in, response}, lenient)
	}
	if err == nil && id.ID != "" {
		err = s.Store.SaveReply(id.ID, k.ID, b, time.Duration(cfg.Settings.ReplyDays)*24*time.Hour)
	}
	if err != nil {
		slog.Error("a reply could not be stored", "error", err)
	}
}

// load reads a stored reply for its owner, or writes the error.
func (s *Server) load(w http.ResponseWriter, r *http.Request) *kept {
	k, fail := s.key(r)
	if fail == nil {
		b, err := s.Store.Reply(r.PathValue("id"), k.ID)
		var out kept
		if err == nil && b != nil && json.Unmarshal(b, &out, lenient) == nil {
			return &out
		}
		fail = &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "invalid_request_error", Message: "Response with id '" + clip(r.PathValue("id")) + "' not found."}
	}
	s.refuse(w, dialect.Responses, fail)
	return nil
}

func (s *Server) storedReply(w http.ResponseWriter, r *http.Request) {
	if x := s.load(w, r); x != nil {
		writeJSON(w, 200, x.Response)
	}
}

func (s *Server) storedInput(w http.ResponseWriter, r *http.Request) {
	if x := s.load(w, r); x != nil {
		b, err := json.Marshal(map[string]any{"object": "list", "data": x.Input, "has_more": false}, json.Deterministic(true), lenient)
		if err != nil {
			s.refuse(w, dialect.Responses, invalid("The stored input can't be shown."))
			return
		}
		writeJSON(w, 200, b)
	}
}

func (s *Server) deleteReply(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Responses, fail)
		return
	}
	id := r.PathValue("id")
	if ok, err := s.Store.DeleteReply(id, k.ID); err != nil || !ok {
		s.refuse(w, dialect.Responses, &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "invalid_request_error", Message: "Response with id '" + clip(id) + "' not found."})
		return
	}
	writeJSON(w, 200, encode(map[string]any{"id": id, "object": "response", "deleted": true}))
}
