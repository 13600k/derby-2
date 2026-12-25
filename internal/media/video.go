package media

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

var sized = regexp.MustCompile(`^([1-9]\d{1,4})x([1-9]\d{1,4})$`)

func (r *Request) readVideo() (fail *dialect.APIError) {
	sent := r.parts
	for _, name := range slices.Sorted(maps.Keys(r.fields)) {
		if v := r.fields[name]; name == "input_reference" || name == "video" {
			sent = append(sent, part{name: name, data: v})
		} else if s := r.text(name); s != "" {
			sent = append(sent, part{name: name, data: []byte(s)})
		}
	}
	r.parts, r.fields, r.body = nil, nil, nil
	for _, p := range sent {
		if p.name == "duration" {
			p.name = "seconds"
		}
		if len(p.data) == 0 || string(p.data) == "null" || p.name != "input_reference" && p.name != "video" || p.isFile() {
			r.parts = append(r.parts, p)
			continue
		}
		v := jsontext.Value(p.data)
		if !v.IsValid(lenient) { // a data URL or link in a form
			v, _ = json.Marshal(string(p.data), lenient)
		}
		if p.name == "video" {
			fail = r.film(v)
		} else {
			fail = r.picture(p.name, v)
		}
		if fail != nil {
			return fail
		}
	}
	if r.text("prompt") == "" {
		return bad("\"prompt\" is missing.")
	}
	if r.Seconds, fail = r.number("seconds", 1); fail != nil {
		return fail
	}
	if r.Size = r.text("size"); r.Size != "" && !sized.MatchString(r.Size) {
		return bad("\"size\" has to be width and height in pixels, such as 1280x720.")
	}
	if n := len(slices.Collect(r.each("video"))); r.Service != caps.Videos && (n > 1 || (n == 1) == (r.Source != "")) {
		return bad("Send one \"video\" to work on: {\"id\": \"video_...\"} for one that was made here, or a file, a data URL or a link as {\"url\": \"...\"}.")
	}
	return nil
}

// film reads the video to edit or continue.
func (r *Request) film(v jsontext.Value) *dialect.APIError {
	var o struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if v.Kind() == '"' {
		_ = json.Unmarshal(v, &o.URL, lenient)
	} else if json.Unmarshal(v, &o, lenient) != nil || o.ID == "" && o.URL == "" {
		return bad("\"video\" has to be {\"id\": \"video_...\"} or {\"url\": \"...\"}.")
	}
	r.Source = o.ID
	if o.URL == "" {
		return nil
	}
	return r.file("video", "video", o.URL)
}

// each goes through the files of a name.
func (r *Request) each(name string) func(func(*part) bool) {
	return func(yield func(*part) bool) {
		for i := range r.parts {
			if p := &r.parts[i]; p.name == name && p.isFile() && !yield(p) {
				return
			}
		}
	}
}

func (r *Request) pick(name string) *part {
	for p := range r.each(name) {
		return p
	}
	return nil
}

// HasFilm reports whether the video to work on came with the request.
func (r *Request) HasFilm() bool { return r.pick("video") != nil }

// Film adds the video to work on, which the router has fetched.
func (r *Request) Film(f File) {
	r.parts = append(r.parts, part{name: "video", file: "video.mp4", kind: f.Type, data: f.Data})
}

// Print stands for everything in the request, so that a repeated one can be
// recognised.
func (r *Request) Print() string {
	h := sha256.New()
	for _, p := range append([]part{{name: string(r.Service)}, {name: "source", data: []byte(r.Source)}}, r.parts...) {
		fmt.Fprintf(h, "%q %q %d ", p.name, p.link, len(p.data))
		h.Write(p.data)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// sound is "true" or "false" if the agent said whether it wants any.
func (r *Request) sound() string {
	if s := r.text("generate_audio"); s != "" {
		return s
	}
	return r.text("generate_sound")
}

// TakesOwn reports whether this kind of endpoint edits a video that it made by
// its own ID. The others have to be sent the video.
func TakesOwn(kind string) bool { return kind != "xai" && kind != "openrouter" && kind != "sdcpp" }

// decisive are settings that decide what the agent gets, so a member that has
// no equivalent can't be used.
var decisive = []string{
	"aspect_ratio", "resolution", "num_frames", "width", "height", "image_reference", "video_reference", "audio_reference",
	"input_references", "frame_images", "reference_images", "timeline_guides", "guide_files", "image", "images",
}

// film writes a request for a video.
func (p *Plan) film() string {
	r, t := p.r, p.to
	edits, longer, source := r.Service == caps.VideoEdits, r.Service == caps.VideoExtensions, r.pick("video")
	if (edits || longer) && t.Source == "" && source == nil {
		return "the video to work on"
	}
	if t.Kind != "openrouter" && t.Kind != "xai" && t.Kind != "gemini" && t.Kind != "sdcpp" {
		return p.openVideo()
	}
	first := r.pick("input_reference")
	set, used := map[string]any{"model": t.Model, "prompt": r.text("prompt")}, []string{"model", "prompt", "input_reference", "video"}
	take := func(name, as string, read func(string) any) {
		s := r.text(name)
		if used = append(used, name); s == "" {
			return
		}
		if v := read(s); v != nil && !t.refuses(r.Service, as) {
			set[as] = v
		} else if !slices.Contains(p.Dropped, name) {
			p.Dropped = append(p.Dropped, name)
		}
	}
	word := func(s string) any { return s }
	whole := func(s string) any {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		return nil
	}
	truth := func(s string) any {
		if b, err := strconv.ParseBool(s); err == nil {
			return b
		}
		return nil
	}
	if !edits { // the length and size of an edited video are those of its source
		take("seconds", "duration", whole)
	}
	if r.Service == caps.Videos {
		used = append(used, "size")
	}
	switch t.Kind {
	case "openrouter":
		take("aspect_ratio", "aspect_ratio", word)
		take("resolution", "resolution", word)
		take("seed", "seed", whole)
		take("user", "user", word)
		take("generate_audio", "generate_audio", truth)
		take("generate_sound", "generate_audio", truth)
		if r.Service == caps.Videos && r.Size != "" {
			set["size"] = r.Size
		}
		if first != nil {
			set["frame_images"] = []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": first.url()}, "frame_type": "first_frame"}}
		}
		if source != nil {
			set["input_references"] = []any{map[string]any{"type": "video_url", "video_url": map[string]any{"url": source.url()}}}
			set["task"] = map[bool]string{true: "edit", false: "extend"}[edits]
		}
		return p.job("/videos", set, used)
	case "xai":
		take("aspect_ratio", "aspect_ratio", word)
		take("resolution", "resolution", word)
		take("user", "user", word)
		take("generate_audio", "generate_audio", truth)
		take("generate_sound", "generate_audio", truth)
		if r.Service == caps.Videos && r.Size != "" {
			ratio, height := shape(r.Size)
			if ratio == "" || !slices.Contains([]string{"480p", "720p", "1080p"}, height) {
				return "videos of " + r.Size
			}
			set["aspect_ratio"], set["resolution"] = ratio, height
		}
		if first != nil {
			set["image"] = map[string]any{"url": first.url()}
		}
		if source != nil {
			set["video"] = map[string]any{"url": source.url()}
		}
		return p.job(map[caps.Service]string{caps.Videos: "/videos/generations", caps.VideoEdits: "/videos/edits", caps.VideoExtensions: "/videos/extensions"}[r.Service], set, used)
	case "gemini":
		return p.interaction(first, source, used)
	}
	take("seed", "seed", whole)
	take("negative_prompt", "negative_prompt", word)
	take("fps", "fps", whole)
	take("num_frames", "video_frames", whole)
	delete(set, "model")
	delete(set, "duration")
	if m := sized.FindStringSubmatch(r.Size); m != nil {
		set["width"], _ = strconv.Atoi(m[1])
		set["height"], _ = strconv.Atoi(m[2])
	}
	if set["video_frames"] == nil && r.Seconds > 0 { // it only knows frames
		rate, ok := set["fps"].(int64)
		if !ok {
			rate = 16
		}
		set["fps"], set["video_frames"] = rate, int64(r.Seconds)*rate
	}
	if first != nil {
		set["init_image"] = base64.StdEncoding.EncodeToString(first.data)
	}
	p.Root = true
	return p.job("/sdcpp/v1/vid_gen", set, used)
}

// interaction writes a request for Gemini.
func (p *Plan) interaction(first, source *part, used []string) string {
	r, t := p.r, p.to
	form, input, task := map[string]any{"type": "video", "delivery": "uri"}, []any{}, "text_to_video"
	inside := func(kind string, x *part) {
		input = append(input, map[string]any{"type": kind, "data": base64.StdEncoding.EncodeToString(x.data), "mime_type": x.mime()})
	}
	set := map[string]any{"model": t.Model, "background": true, "response_format": form}
	most := 15
	switch {
	case r.Service == caps.VideoEdits:
		task = "edit"
	case r.Service == caps.VideoExtensions:
		task, most = "extend", 10
	case first != nil:
		task = "image_to_video"
	}
	if t.Source != "" {
		set["previous_interaction_id"] = t.Source
	} else if source != nil {
		inside("video", source)
	}
	if first != nil {
		inside("image", first)
	}
	set["input"] = append(input, map[string]any{"type": "text", "text": r.text("prompt")})
	set["generation_config"] = map[string]any{"video_config": map[string]any{"task": task}}
	if n := r.Seconds; n > 0 && task != "edit" {
		if n < 3 || n > most {
			return fmt.Sprintf("videos of %d seconds", n)
		}
		form["duration"] = strconv.Itoa(n) + "s"
	}
	if r.Service == caps.Videos {
		used = append(used, "aspect_ratio", "resolution")
		for _, name := range []string{"aspect_ratio", "resolution"} {
			if s := r.text(name); s != "" {
				form[name] = s
			}
		}
		if r.Size != "" {
			form["aspect_ratio"], form["resolution"] = shape(r.Size)
			if ratio := form["aspect_ratio"]; ratio != "16:9" && ratio != "9:16" || !slices.Contains([]any{"360p", "720p", "1080p"}, form["resolution"]) {
				return "videos of " + r.Size
			}
		}
	}
	if r.sound() == "true" { // it always has sound
		used = append(used, "generate_audio", "generate_sound")
	}
	return p.job("/interactions", set, used)
}

// openVideo writes a request in the shape of OpenAI's API, which vLLM-Omni has
// taken over.
func (p *Plan) openVideo() string {
	r, t := p.r, p.to
	path := map[caps.Service]string{caps.Videos: "/videos", caps.VideoEdits: "/videos/edits", caps.VideoExtensions: "/videos/extensions"}[r.Service]
	if t.NoLinks {
		for _, x := range r.parts {
			if slices.Contains(decisive, x.name) && !x.isFile() && leads(x.data) {
				return "links in " + x.name + ", which only the server itself could open. Send the file"
			}
		}
	}
	if t.Source == "" {
		p.form(path, map[string]any{"model": t.Model})
		return ""
	}
	set := map[string]any{"model": t.Model, "video": map[string]any{"id": t.Source}}
	for _, x := range r.parts {
		switch {
		case set[x.name] != nil || x.isFile():
		case t.refuses(r.Service, x.name):
			p.Dropped = append(p.Dropped, x.name)
		default:
			set[x.name] = string(x.data)
		}
	}
	p.body(path, set)
	return ""
}

// job writes a JSON body, and names the settings that it leaves out.
func (p *Plan) job(path string, set map[string]any, used []string) string {
	for _, x := range p.r.parts {
		switch {
		case slices.Contains(used, x.name) || slices.Contains(p.Dropped, x.name) || len(x.data) == 0 && !x.isFile():
		case slices.Contains(decisive, x.name):
			return x.name
		default:
			p.Dropped = append(p.Dropped, x.name)
		}
	}
	p.body(path, set)
	return ""
}

func (p *Plan) body(path string, set map[string]any) {
	slices.Sort(p.Dropped)
	b, err := json.Marshal(set, json.Deterministic(true), lenient)
	if err != nil {
		panic("media: " + err.Error())
	}
	p.Path, p.Type, p.Parts = path, "application/json", [][]byte{b}
}

// mime is the type of a picture or video, whatever the agent called it.
func (p *part) mime() string {
	switch {
	case p.name != "video":
		return pictureType(*p)
	case strings.HasPrefix(p.kind, "video/"):
		return clean.Replace(p.kind)
	}
	return "video/mp4"
}

// url returns a file as a data URL.
func (p *part) url() string {
	return "data:" + p.mime() + ";base64," + base64.StdEncoding.EncodeToString(p.data)
}

// shape turns 1280x720 into 16:9 and 720p. The ratio is empty if it has no
// usual name.
func shape(size string) (ratio, height string) {
	m := sized.FindStringSubmatch(size)
	w, _ := strconv.ParseFloat(m[1], 64)
	h, _ := strconv.ParseFloat(m[2], 64)
	for _, r := range [][2]float64{{16, 9}, {9, 16}, {1, 1}, {4, 3}, {3, 4}, {3, 2}, {2, 3}, {21, 9}, {5, 2}} {
		if math.Abs(w/h*r[1]/r[0]-1) < 0.01 {
			ratio = fmt.Sprintf("%g:%g", r[0], r[1])
			break
		}
	}
	return ratio, fmt.Sprintf("%gp", min(w, h))
}

// Door is an address of a member's API, below the endpoint's own address. Root
// means below that of the server, without its /v1.
type Door struct {
	Method, Path string
	Root         bool
}

func at(id string) string {
	if strings.Trim(id, ".") == "" { // would lead to another directory
		return strings.ReplaceAll(id, ".", "%2E")
	}
	return url.PathEscape(id)
}

// ClipState is where a member says how far a video is.
func ClipState(kind, id string) Door {
	switch kind {
	case "gemini":
		return Door{"GET", "/interactions/" + at(id), false}
	case "sdcpp":
		return Door{"GET", "/sdcpp/v1/jobs/" + at(id), true}
	}
	return Door{"GET", "/videos/" + at(id), false}
}

// ClipFile is where a member keeps the video. It is empty if ClipState leads to
// it.
func ClipFile(kind, id string) Door {
	switch kind {
	case "gemini", "sdcpp", "xai":
		return Door{}
	case "openrouter":
		return Door{"GET", "/videos/" + at(id) + "/content?index=0", false}
	}
	return Door{"GET", "/videos/" + at(id) + "/content", false}
}

// ClipEnd is how to stop a job, or to delete a finished one. It is empty if the
// member has no way to do it.
func ClipEnd(kind, id string, done bool) Door {
	switch {
	case kind == "openrouter" || kind == "xai" || kind == "sdcpp" && done:
		return Door{}
	case kind == "gemini" && done:
		return Door{"DELETE", "/interactions/" + at(id), false}
	case kind == "gemini":
		return Door{"POST", "/interactions/" + at(id) + "/cancel", false}
	case kind == "sdcpp":
		return Door{"POST", "/sdcpp/v1/jobs/" + at(id) + "/cancel", true}
	}
	return Door{"DELETE", "/videos/" + at(id), false}
}

// The states of a video.
const (
	Queued    = "queued"
	Making    = "in_progress"
	Completed = "completed"
	Failed    = "failed"
)

// Clip is what a member says about a video.
type Clip struct {
	ID       string
	State    string
	Progress int // in percent
	Seconds  float64
	Size     string
	Cost     float64
	Priced   bool  // the member named the cost
	Expires  int64 // when the member deletes it
	// The video itself, if the member included it, or where it is.
	File []byte
	Type string
	Link string
	Fail *dialect.APIError // why there is no video
}

var states = map[string]string{
	"queued": Queued, "pending": Queued, "completed": Completed, "done": Completed, "failed": Failed, "error": Failed, "expired": Failed,
	"cancelled": Failed, "canceled": Failed, "incomplete": Failed, "requires_action": Failed,
}

// ReadClip reads a member's answer to a new job, or about one. The video itself
// is only unpacked if it is wanted.
func ReadClip(kind string, body []byte, whole bool) (*Clip, *dialect.APIError) {
	c, top, status := &Clip{}, map[string]jsontext.Value{}, ""
	if json.Unmarshal(body, &top, lenient) != nil {
		return nil, wrong("The member's answer about the video can't be read.")
	}
	get := func(name string, to any) { _ = json.Unmarshal(top[name], to, lenient) }
	get("status", &status)
	if kind == "xai" {
		get("request_id", &c.ID)
	} else {
		get("id", &c.ID)
	}
	switch {
	case kind == "xai" && status == "" && c.ID != "":
		status = "queued"
	case status == "" || kind != "xai" && c.ID == "":
		return nil, wrong("The member's answer about the video can't be read.")
	case kind == "xai" && status == "pending":
		status = Making
	}
	if c.State = states[status]; c.State == "" {
		c.State = Making
	}
	number := func(v jsontext.Value, most float64) (f float64) {
		if v.Kind() == '"' {
			var s string
			_ = json.Unmarshal(v, &s, lenient)
			v = jsontext.Value(s)
		}
		if json.Unmarshal(v, &f) != nil || !(f > 0 && f < most) {
			return 0
		}
		return f
	}
	c.Progress = min(count(number(top["progress"], 1e6)), 100)
	if c.Seconds = number(top["duration_s"], 1e6); c.Seconds == 0 {
		c.Seconds = number(top["seconds"], 1e6)
	}
	if get("size", &c.Size); !sized.MatchString(c.Size) {
		c.Size = ""
	}
	c.Expires = int64(number(top["expires_at"], 1e11))
	var used struct {
		Cost jsontext.Value `json:"cost"`
	}
	if get("usage", &used); used.Cost.Kind() == '0' {
		c.Cost, c.Priced = number(used.Cost, 1e9), true
	}

	code, message := why(top)
	var data jsontext.Value
	switch kind {
	case "xai":
		var v struct {
			URL      string         `json:"url"`
			Duration jsontext.Value `json:"duration"`
		}
		get("video", &v)
		if c.Link = v.URL; v.Duration != nil {
			c.Seconds = number(v.Duration, 1e6)
		}
		if c.State == Completed && c.Link == "" {
			c.State, code, message = Failed, "content_policy_violation", "The video was made, but withheld by the provider's moderation."
		}
	case "gemini":
		var said string
		data, said = c.output(top["steps"])
		if c.State == Completed && c.Link == "" && len(data) < 3 {
			c.State, code, message = Failed, "content_policy_violation", said
			if said == "" {
				code, message = "server_error", "The member finished without making a video."
			}
		}
	case "sdcpp":
		var v struct {
			Type   string         `json:"mime_type"`
			Rate   jsontext.Value `json:"fps"`
			Frames jsontext.Value `json:"frame_count"`
			Data   jsontext.Value `json:"b64_json"`
		}
		get("result", &v)
		if rate := number(v.Rate, 1e4); rate > 0 {
			c.Seconds = min(number(v.Frames, 1e6)/rate, 1e6-1)
		}
		if c.Type, data = v.Type, v.Data; c.State == Completed && len(data) < 3 {
			c.State, code, message = Failed, "server_error", "The member finished without making a video."
		}
	}
	switch c.State {
	case Completed:
		c.Progress = 100
		if whole && data != nil && (json.Unmarshal(data, &c.File) != nil || len(c.File) == 0) {
			return nil, wrong("The member's video is not valid base64.")
		}
	case Failed:
		if message == "" {
			message = "The member could not make the video. It says: " + status + "."
		}
		c.Fail = &dialect.APIError{Class: classOf(strings.ToLower(code)), Status: 502, Type: "api_error", Code: code, Message: message}
		c.Link = ""
	}
	return c, nil
}

// output finds the video in Gemini's reply, or else what it wrote.
func (c *Clip) output(steps jsontext.Value) (data jsontext.Value, said string) {
	var all []struct {
		Type    string         `json:"type"`
		Content jsontext.Value `json:"content"`
	}
	_ = json.Unmarshal(steps, &all, lenient)
	for _, s := range all {
		var content []struct {
			Type string         `json:"type"`
			Text string         `json:"text"`
			MIME string         `json:"mime_type"`
			URI  string         `json:"uri"`
			Data jsontext.Value `json:"data"`
		}
		if s.Type != "model_output" || json.Unmarshal(s.Content, &content, lenient) != nil {
			continue
		}
		for _, x := range content {
			switch x.Type {
			case "video":
				c.Type, c.Link, data = x.MIME, x.URI, x.Data
			case "text":
				said += x.Text
			}
		}
	}
	return data, said
}

// why finds the reason of a failure, which is an object, a list or just text.
func why(top map[string]jsontext.Value) (code, message string) {
	all := []jsontext.Value{top["error"]}
	var list []jsontext.Value
	_ = json.Unmarshal(top["errors"], &list, lenient)
	for _, v := range append(all, list...) {
		if v.Kind() == '"' {
			_ = json.Unmarshal(v, &message, lenient)
			return "", message
		}
		var e map[string]jsontext.Value
		if v.Kind() != '{' || json.Unmarshal(v, &e, lenient) != nil {
			continue
		}
		if _ = json.Unmarshal(e["message"], &message, lenient); e["code"].Kind() == '"' {
			_ = json.Unmarshal(e["code"], &code, lenient)
		} else {
			code = string(e["code"])
		}
		return code, message
	}
	return "", ""
}

// classOf sorts the codes that providers use for a failed video.
func classOf(code string) dialect.Class {
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(code, w) })
	}
	switch {
	case has("quota", "credit", "billing", "spend"):
		return dialect.Quota
	case has("rate_limit", "resource_exhausted", "too_many") || code == "429":
		return dialect.RateLimit
	case has("policy", "moderation", "safety", "content_filter", "blocked", "prohibited"):
		return dialect.Policy
	case has("overloaded", "unavailable") || code == "503":
		return dialect.Overloaded
	case has("internal", "server_error", "api_error", "deadline", "timeout", "generation_failed") || len(code) == 3 && code[0] == '5':
		return dialect.Server
	}
	return dialect.BadRequest
}
