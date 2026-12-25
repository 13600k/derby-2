package media

import (
	"encoding/base64"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

const dot = "\x89PNG\r\n\x1a\nrest"

var (
	dotURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(dot))
	film   = File{Type: "video/mp4", Data: []byte("\x00\x00\x00\x18ftypmp42 a film")}
	reel   = "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(film.Data)
)

func TestVideoRequestsThatMakeNoSense(t *testing.T) {
	for name, x := range map[string]struct {
		s    caps.Service
		body string
		says string
	}{
		"no prompt":        {caps.Videos, `{"model":"m"}`, "prompt"},
		"no whole seconds": {caps.Videos, `{"model":"m","prompt":"x","seconds":"4.5"}`, "seconds"},
		"no size":          {caps.Videos, `{"model":"m","prompt":"x","size":"large"}`, "size"},
		"a huge size":      {caps.Videos, `{"model":"m","prompt":"x","size":"99999999999999999999x1"}`, "size"},
		"a file ID":        {caps.Videos, `{"model":"m","prompt":"x","input_reference":{"file_id":"file_1"}}`, "file_id"},
		"no source":        {caps.VideoEdits, `{"model":"m","prompt":"x"}`, "video"},
		"an odd source":    {caps.VideoEdits, `{"model":"m","prompt":"x","video":{"id":7}}`, "video"},
		"two sources":      {caps.VideoExtensions, `{"model":"m","prompt":"x","video":{"id":"video_1","url":"https://a.example/x.mp4"}}`, "video"},
		"a local file":     {caps.VideoEdits, `{"model":"m","prompt":"x","video":{"url":"file:///etc/passwd"}}`, "video"},
	} {
		if _, fail := Read(x.s, "application/json", []byte(x.body)); fail == nil || !strings.Contains(fail.Message, x.says) || fail.Status != 400 {
			t.Errorf("%s: %v", name, fail)
		}
	}
}

func TestVideoRequest(t *testing.T) {
	for name, r := range map[string]*Request{
		"JSON":        read(t, caps.Videos, `{"model":"m","prompt":"A cat","seconds":4,"size":"1280x720","input_reference":{"image_url":"`+dotURL+`"}}`),
		"a form":      upload(t, caps.Videos, "model", "m", "prompt", "A cat", "seconds", "4", "size", "1280x720", "input_reference", "@"+dot),
		"by its name": read(t, caps.Videos, `{"model":"m","prompt":"A cat","duration":"4","size":"1280x720","input_reference":"`+dotURL+`"}`),
	} {
		if r.Model != "m" || r.Seconds != 4 || r.Size != "1280x720" || r.pick("input_reference") == nil || string(r.pick("input_reference").data) != dot {
			t.Errorf("%s: %+v", name, r)
		}
	}
	r := read(t, caps.VideoEdits, `{"prompt":"Make it blue","video":{"id":"video_12"}}`)
	if r.Source != "video_12" || r.Model != "" || r.HasFilm() {
		t.Errorf("%+v", r)
	}
	for _, r := range []*Request{
		read(t, caps.VideoEdits, `{"model":"m","prompt":"x","video":{"url":"`+reel+`"}}`),
		read(t, caps.VideoEdits, `{"model":"m","prompt":"x","video":"`+reel+`"}`),
		upload(t, caps.VideoEdits, "model", "m", "prompt", "x", "video", "@"+string(film.Data)),
	} {
		if !r.HasFilm() || r.Source != "" || string(r.pick("video").data) != string(film.Data) {
			t.Errorf("%+v", r)
		}
	}
	if r = upload(t, caps.VideoEdits, "prompt", "x", "video", `{"id":"video_12"}`); r.Source != "video_12" || r.HasFilm() {
		t.Errorf("%+v", r)
	}
	if r = read(t, caps.VideoEdits, `{"model":"m","prompt":"x","video":{"url":"https://a.example/x.mp4"}}`); len(r.Links()) != 1 || !r.HasFilm() {
		t.Errorf("%+v", r)
	}
}

func TestVideoAsEachWantsIt(t *testing.T) {
	plain := `{"model":"m","prompt":"A cat","seconds":"4","size":"1280x720","seed":7,"user":"u"`
	from := `,"input_reference":{"image_url":"` + dotURL + `"}}`
	picture := obj{"image_url": obj{"url": dotURL}, "type": "image_url", "frame_type": "first_frame"}
	for name, x := range map[string]struct {
		kind, body, path string
		root             bool
		want             obj
		dropped          string
	}{
		"openrouter": {"openrouter", plain + from, "/videos", false, obj{"model": "its", "prompt": "A cat", "duration": 4.0, "size": "1280x720", "seed": 7.0, "user": "u", "frame_images": []any{picture}}, ""},
		"xai":        {"xai", plain + from, "/videos/generations", false, obj{"model": "its", "prompt": "A cat", "duration": 4.0, "aspect_ratio": "16:9", "resolution": "720p", "image": obj{"url": dotURL}, "user": "u"}, "seed"},
		"xai, by its own names": {"xai", `{"model":"m","prompt":"A cat","aspect_ratio":"5:2","resolution":"480p","generate_audio":false}`, "/videos/generations", false,
			obj{"model": "its", "prompt": "A cat", "aspect_ratio": "5:2", "resolution": "480p", "generate_audio": false}, ""},
		"gemini": {"gemini", plain + from, "/interactions", false, obj{"model": "its", "background": true,
			"input":             []any{obj{"type": "image", "data": strings.TrimPrefix(dotURL, "data:image/png;base64,"), "mime_type": "image/png"}, obj{"type": "text", "text": "A cat"}},
			"response_format":   obj{"type": "video", "delivery": "uri", "duration": "4s", "aspect_ratio": "16:9", "resolution": "720p"},
			"generation_config": obj{"video_config": obj{"task": "image_to_video"}}}, "seed user"},
		"gemini, only words": {"gemini", `{"model":"m","prompt":"A cat"}`, "/interactions", false, obj{"model": "its", "background": true, "input": []any{obj{"type": "text", "text": "A cat"}},
			"response_format": obj{"type": "video", "delivery": "uri"}, "generation_config": obj{"video_config": obj{"task": "text_to_video"}}}, ""},
		"sdcpp": {"sdcpp", plain + from, "/sdcpp/v1/vid_gen", true, obj{"prompt": "A cat", "width": 1280.0, "height": 720.0, "video_frames": 64.0, "fps": 16.0, "seed": 7.0,
			"init_image": strings.TrimPrefix(dotURL, "data:image/png;base64,")}, "user"},
		"sdcpp, by frames": {"sdcpp", `{"model":"m","prompt":"A cat","seconds":2,"fps":24,"negative_prompt":"dogs"}`, "/sdcpp/v1/vid_gen", true, obj{"prompt": "A cat", "video_frames": 48.0, "fps": 24.0, "negative_prompt": "dogs"}, ""},
	} {
		p := write(t, read(t, caps.Videos, x.body), Target{Kind: x.kind, Model: "its", NoLinks: true})
		if got := js(t, join(p)); p.Path != x.path || p.Root != x.root || p.Type != "application/json" || !reflect.DeepEqual(got, x.want) {
			t.Errorf("%s: %s %v\nwant %v", name, p.Path, got, x.want)
		}
		if got := strings.Join(p.Dropped, " "); got != x.dropped {
			t.Errorf("%s: dropped %q", name, got)
		}
	}
	for _, kind := range []string{"vllm", "custom"} {
		p := write(t, read(t, caps.Videos, `{"model":"m","prompt":"A cat","seconds":4,"num_frames":33,"extra_params":{"a":1},"input_reference":{"image_url":"`+dotURL+`"}}`), Target{Kind: kind, Model: "its", NoLinks: true})
		f := fields(t, p)
		if !strings.Contains(string(join(p)), "Content-Type: image/png\r\n") {
			t.Errorf("%s: the picture has no type", kind)
		}
		if p.Path != "/videos" || p.Root || !reflect.DeepEqual(f, map[string][]string{"model": {"its"}, "prompt": {"A cat"}, "seconds": {"4"}, "num_frames": {"33"}, "extra_params": {`{"a":1}`}, "input_reference": {dot}}) {
			t.Errorf("%s: %s %q", kind, p.Path, f)
		}
	}
}

func join(p *Plan) (b []byte) {
	for _, x := range p.Parts {
		b = append(b, x...)
	}
	return b
}

func TestVideoEditsAsEachWantsThem(t *testing.T) {
	edit, longer := `{"prompt":"Make it blue","video":{"id":"video_1"}}`, `{"prompt":"Go on","seconds":"6","video":{"id":"video_1"}}`
	clip, reference := base64.StdEncoding.EncodeToString(film.Data), []any{obj{"type": "video_url", "video_url": obj{"url": reel}}}
	for name, x := range map[string]struct {
		s                        caps.Service
		kind, source, body, path string
		want                     obj
	}{
		"xai":             {caps.VideoEdits, "xai", "", edit, "/videos/edits", obj{"model": "its", "prompt": "Make it blue", "video": obj{"url": reel}}},
		"xai, longer":     {caps.VideoExtensions, "xai", "", longer, "/videos/extensions", obj{"model": "its", "prompt": "Go on", "duration": 6.0, "video": obj{"url": reel}}},
		"openrouter":      {caps.VideoEdits, "openrouter", "", edit, "/videos", obj{"model": "its", "prompt": "Make it blue", "task": "edit", "input_references": reference}},
		"openrouter, too": {caps.VideoExtensions, "openrouter", "", longer, "/videos", obj{"model": "its", "prompt": "Go on", "duration": 6.0, "task": "extend", "input_references": reference}},
		"gemini": {caps.VideoEdits, "gemini", "", edit, "/interactions", obj{"model": "its", "background": true, "input": []any{obj{"type": "video", "data": clip, "mime_type": "video/mp4"}, obj{"type": "text", "text": "Make it blue"}},
			"response_format": obj{"type": "video", "delivery": "uri"}, "generation_config": obj{"video_config": obj{"task": "edit"}}}},
		"gemini, its own": {caps.VideoExtensions, "gemini", "v1_9", longer, "/interactions", obj{"model": "its", "background": true, "previous_interaction_id": "v1_9", "input": []any{obj{"type": "text", "text": "Go on"}},
			"response_format": obj{"type": "video", "delivery": "uri", "duration": "6s"}, "generation_config": obj{"video_config": obj{"task": "extend"}}}},
		"custom, its own": {caps.VideoExtensions, "custom", "vid 9", longer, "/videos/extensions", obj{"model": "its", "prompt": "Go on", "seconds": "6", "video": obj{"id": "vid 9"}}},
	} {
		r := read(t, x.s, x.body)
		if r.Film(film); x.source != "" {
			r = read(t, x.s, x.body)
		}
		p := write(t, r, Target{Kind: x.kind, Model: "its", Source: x.source})
		if got := js(t, join(p)); p.Path != x.path || !reflect.DeepEqual(got, x.want) {
			t.Errorf("%s: %s %v\nwant %v", name, p.Path, got, x.want)
		}
	}
	r := read(t, caps.VideoEdits, edit)
	r.Film(film)
	p := write(t, r, Target{Kind: "custom", Model: "its"})
	if f := fields(t, p); p.Path != "/videos/edits" || !reflect.DeepEqual(f, map[string][]string{"model": {"its"}, "prompt": {"Make it blue"}, "video": {string(film.Data)}}) {
		t.Errorf("%s %q", p.Path, f)
	}
	// A form need not say what kind of file it is.
	r = read(t, caps.VideoEdits, edit)
	r.Film(File{Type: "application/octet-stream", Data: film.Data})
	for _, kind := range []string{"xai", "gemini", "openrouter", "custom"} {
		if b := string(join(write(t, r, Target{Kind: kind, Model: "its"}))); !strings.Contains(b, "video/mp4") {
			t.Errorf("%s: no type in %.200s", kind, b)
		}
	}
	// The film is only known by an ID that means nothing to this member.
	if _, lacks := read(t, caps.VideoEdits, edit).Write(Target{Kind: "xai", Model: "its"}); lacks == "" {
		t.Error("an unknown source was sent")
	}
	for kind, own := range map[string]bool{"custom": true, "gemini": true, "xai": false, "openrouter": false} {
		if TakesOwn(kind) != own {
			t.Error(kind)
		}
	}
}

func TestVideosAMemberCanNotMake(t *testing.T) {
	for _, x := range []struct{ kind, more, lacks string }{
		{"gemini", `"seconds":2`, "2 seconds"},
		{"gemini", `"size":"1000x1000"`, "1000x1000"},
		{"xai", `"size":"832x480"`, "832x480"},
		{"xai", `"image_reference":{"image_url":"` + dotURL + `"}`, "image_reference"},
		{"sdcpp", `"aspect_ratio":"16:9"`, "aspect_ratio"},
		{"openrouter", `"audio_reference":{"audio_url":"data:audio/wav;base64,AAAA"}`, "audio_reference"},
		{"vllm", `"image_reference":[{"image_url":"http://10.0.0.1/x.png"}]`, "image_reference"},
	} {
		_, lacks := read(t, caps.Videos, `{"model":"m","prompt":"x",`+x.more+`}`).Write(Target{Kind: x.kind, Model: "its", NoLinks: true})
		if !strings.Contains(lacks, x.lacks) {
			t.Errorf("%s %s: %q", x.kind, x.more, lacks)
		}
	}
	s := caps.Set{}
	s.Put("max_seconds", 8, caps.Reported)
	s.Put("video_sizes", []string{"1280x720"}, caps.Reported)
	for _, k := range []string{"video_from_image", "video_edits", "video_extensions", "sound"} {
		s.Put(k, false, caps.Reported)
	}
	for _, x := range []struct {
		s           caps.Service
		more, lacks string
	}{
		{caps.Videos, `"seconds":8,"size":"1280x720"`, ""},
		{caps.Videos, `"seconds":9`, "9 seconds"},
		{caps.Videos, `"size":"720x1280"`, "720x1280"},
		{caps.Videos, `"generate_audio":true`, "sound"},
		{caps.Videos, `"generate_sound":true`, "sound"},
		{caps.Videos, `"generate_sound":false`, ""},
		{caps.Videos, `"input_reference":"` + dotURL + `"`, "picture"},
		{caps.VideoEdits, `"video":{"id":"video_1"}`, "editing"},
		{caps.VideoExtensions, `"video":{"id":"video_1"}`, "continuing"},
	} {
		if got := read(t, x.s, `{"model":"m","prompt":"x",`+x.more+`}`).Missing(s); (got == "") != (x.lacks == "") || !strings.Contains(got, x.lacks) {
			t.Errorf("%s: %q", x.more, got)
		}
	}
	// An agent can't make a server load weights from anywhere.
	p := write(t, read(t, caps.Videos, `{"model":"m","prompt":"x","frame_interpolation_model_path":"someone/weights","lora":{"path":"https://a.example/x"}}`), Target{Kind: "vllm", Model: "its", NoLinks: true})
	if got := strings.Join(p.Dropped, " "); got != "frame_interpolation_model_path lora" {
		t.Errorf("dropped %q", got)
	}
}

func TestClips(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(film.Data)
	for name, x := range map[string]struct {
		kind, body string
		want       Clip
		class      dialect.Class
		says       string
	}{
		"vllm, new":        {"vllm", `{"id":"video_gen_1","object":"video","status":"queued","progress":0,"model":"wan","prompt":"A cat","seconds":"4","size":"1280x720"}`, Clip{ID: "video_gen_1", State: "queued", Seconds: 4, Size: "1280x720"}, "", ""},
		"vllm, done":       {"vllm", `{"id":"video_gen_1","status":"completed","progress":100,"seconds":"4","duration_s":4.05,"size":"1280x720","expires_at":1893456000}`, Clip{ID: "video_gen_1", State: "completed", Progress: 100, Seconds: 4.05, Size: "1280x720", Expires: 1893456000}, "", ""},
		"vllm, failed":     {"vllm", `{"id":"video_gen_1","status":"failed","error":{"code":500,"message":"CUDA out of memory"}}`, Clip{ID: "video_gen_1", State: "failed"}, dialect.Server, "CUDA out of memory"},
		"custom, blocked":  {"custom", `{"id":"v","status":"failed","error":{"code":"moderation_blocked","message":"No."}}`, Clip{ID: "v", State: "failed"}, dialect.Policy, "No."},
		"openrouter, new":  {"openrouter", `{"id":"gen-vid-1-a","polling_url":"https://eu.openrouter.ai/api/v1/videos/gen-vid-1-a","status":"pending"}`, Clip{ID: "gen-vid-1-a", State: "queued"}, "", ""},
		"openrouter":       {"openrouter", `{"id":"gen-vid-1-a","polling_url":"x","status":"in_progress","progress":33.4}`, Clip{ID: "gen-vid-1-a", State: "in_progress", Progress: 33}, "", ""},
		"openrouter, done": {"openrouter", `{"id":"gen-vid-1-a","polling_url":"x","status":"completed","usage":{"cost":0.5}}`, Clip{ID: "gen-vid-1-a", State: "completed", Progress: 100, Cost: 0.5, Priced: true}, "", ""},
		"openrouter, late": {"openrouter", `{"id":"gen-vid-1-a","polling_url":"x","status":"expired"}`, Clip{ID: "gen-vid-1-a", State: "failed"}, dialect.BadRequest, "expired"},
		"openrouter, why":  {"openrouter", `{"id":"gen-vid-1-a","polling_url":"x","status":"failed","error":"The provider is down"}`, Clip{ID: "gen-vid-1-a", State: "failed"}, dialect.BadRequest, "The provider is down"},
		"xai, new":         {"xai", `{"request_id":"d97"}`, Clip{ID: "d97", State: "queued"}, "", ""},
		"xai":              {"xai", `{"status":"pending","progress":40}`, Clip{State: "in_progress", Progress: 40}, "", ""},
		"xai, done":        {"xai", `{"status":"done","video":{"url":"https://vidgen.x.ai/a.mp4","duration":8,"respect_moderation":true}}`, Clip{State: "completed", Progress: 100, Seconds: 8, Link: "https://vidgen.x.ai/a.mp4"}, "", ""},
		"xai, withheld":    {"xai", `{"status":"done","video":{"duration":8,"respect_moderation":false}}`, Clip{State: "failed", Seconds: 8}, dialect.Policy, "withheld"},
		"xai, failed":      {"xai", `{"status":"failed","error":{"code":"invalid_argument","message":"Prompt cannot be empty."}}`, Clip{State: "failed"}, dialect.BadRequest, "Prompt cannot be empty."},
		"xai, broken":      {"xai", `{"status":"failed","error":{"code":"internal_error","message":"Oops."}}`, Clip{State: "failed"}, dialect.Server, "Oops."},
		"gemini, new":      {"gemini", `{"id":"v1_9","status":"in_progress","object":"interaction"}`, Clip{ID: "v1_9", State: "in_progress"}, "", ""},
		"gemini, a link": {"gemini", `{"id":"v1_9","status":"completed","steps":[{"type":"user_input","content":[{"type":"video","data":"AAAA"}]},{"type":"thought","content":[{"type":"thought","text":"hm"}]},{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","uri":"https://generativelanguage.googleapis.com/v1beta/files/a:download?alt=media"}]}]}`,
			Clip{ID: "v1_9", State: "completed", Progress: 100, Type: "video/mp4", Link: "https://generativelanguage.googleapis.com/v1beta/files/a:download?alt=media"}, "", ""},
		"gemini, inside":  {"gemini", `{"id":"v1_9","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"` + data + `"}]}]}`, Clip{ID: "v1_9", State: "completed", Progress: 100, Type: "video/mp4", File: film.Data}, "", ""},
		"gemini, words":   {"gemini", `{"id":"v1_9","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"I can't make that."}]}]}`, Clip{ID: "v1_9", State: "failed"}, dialect.Policy, "I can't make that."},
		"gemini, limited": {"gemini", `{"id":"v1_9","status":"failed","errors":[{"code":"RESOURCE_EXHAUSTED","message":"Too many requests per minute."}]}`, Clip{ID: "v1_9", State: "failed"}, dialect.RateLimit, "Too many requests per minute."},
		"gemini, quota":   {"gemini", `{"id":"v1_9","status":"failed","errors":[{"code":"quota_exceeded","message":"Out of quota."}]}`, Clip{ID: "v1_9", State: "failed"}, dialect.Quota, "Out of quota."},
		"gemini, stopped": {"gemini", `{"id":"v1_9","status":"cancelled"}`, Clip{ID: "v1_9", State: "failed"}, dialect.BadRequest, "cancelled"},
		"sdcpp, new":      {"sdcpp", `{"id":"job_1","kind":"vid_gen","status":"queued","poll_url":"/sdcpp/v1/jobs/job_1"}`, Clip{ID: "job_1", State: "queued"}, "", ""},
		"sdcpp":           {"sdcpp", `{"id":"job_1","status":"generating","result":null,"error":null}`, Clip{ID: "job_1", State: "in_progress"}, "", ""},
		"sdcpp, done":     {"sdcpp", `{"id":"job_1","status":"completed","result":{"output_format":"webm","mime_type":"video/webm","fps":16,"frame_count":33,"b64_json":"` + data + `"},"error":null}`, Clip{ID: "job_1", State: "completed", Progress: 100, Seconds: 2.0625, Type: "video/webm", File: film.Data}, "", ""},
		"sdcpp, failed":   {"sdcpp", `{"id":"job_1","status":"failed","result":null,"error":{"code":"generation_failed","message":"generate_video returned no results"}}`, Clip{ID: "job_1", State: "failed"}, dialect.Server, "returned no results"},
		"something new":   {"custom", `{"id":"v","status":"dreaming"}`, Clip{ID: "v", State: "in_progress"}, "", ""},
	} {
		got, fail := ReadClip(x.kind, []byte(x.body), true)
		if fail != nil {
			t.Errorf("%s: %v", name, fail)
			continue
		}
		why := got.Fail
		if got.Fail = nil; !reflect.DeepEqual(*got, x.want) {
			t.Errorf("%s: %+v\nwant %+v", name, *got, x.want)
		}
		if (why != nil) != (x.class != "") || why != nil && (why.Class != x.class || !strings.Contains(why.Message, x.says)) {
			t.Errorf("%s: %v", name, why)
		}
	}
	// Without the file, it only says that there is one.
	if c, _ := ReadClip("sdcpp", []byte(`{"id":"j","status":"completed","result":{"b64_json":"`+data+`"}}`), false); c == nil || c.State != "completed" || c.File != nil {
		t.Errorf("%+v", c)
	}
	for kind, body := range map[string]string{"vllm": `[]`, "xai": `{}`, "openrouter": `{"id":"a"}`, "gemini": `{"id":5}`, "sdcpp": `<html>`, "custom": `{"status":7}`} {
		if c, fail := ReadClip(kind, []byte(body), true); fail == nil || fail.Class != dialect.Server {
			t.Errorf("%s took %s for %+v", kind, body, c)
		}
	}
	if c, fail := ReadClip("sdcpp", []byte(`{"id":"j","status":"completed","result":{"b64_json":"!!"}}`), true); fail == nil {
		t.Errorf("no video was taken for one: %+v", c)
	}
}

func TestWhereAClipIs(t *testing.T) {
	for kind, want := range map[string][4]Door{
		"custom":     {{"GET", "/videos/a%2Fb", false}, {"GET", "/videos/a%2Fb/content", false}, {"DELETE", "/videos/a%2Fb", false}, {"DELETE", "/videos/a%2Fb", false}},
		"vllm":       {{"GET", "/videos/a%2Fb", false}, {"GET", "/videos/a%2Fb/content", false}, {"DELETE", "/videos/a%2Fb", false}, {"DELETE", "/videos/a%2Fb", false}},
		"openrouter": {{"GET", "/videos/a%2Fb", false}, {"GET", "/videos/a%2Fb/content?index=0", false}, {}, {}},
		"xai":        {{"GET", "/videos/a%2Fb", false}, {}, {}, {}},
		"gemini":     {{"GET", "/interactions/a%2Fb", false}, {}, {"POST", "/interactions/a%2Fb/cancel", false}, {"DELETE", "/interactions/a%2Fb", false}},
		"sdcpp":      {{"GET", "/sdcpp/v1/jobs/a%2Fb", true}, {}, {"POST", "/sdcpp/v1/jobs/a%2Fb/cancel", true}, {}},
	} {
		if got := [4]Door{ClipState(kind, "a/b"), ClipFile(kind, "a/b"), ClipEnd(kind, "a/b", false), ClipEnd(kind, "a/b", true)}; got != want {
			t.Errorf("%s: %+v", kind, got)
		}
	}
	if d := ClipState("custom", ".."); strings.Contains(d.Path, "..") {
		t.Errorf("a member's ID leads elsewhere: %s", d.Path)
	}
}

func TestThePrintOfARequest(t *testing.T) {
	same := []*Request{
		read(t, caps.Videos, `{"model":"m","prompt":"A cat","seconds":4}`), read(t, caps.Videos, `{"seconds":"4","prompt":"A cat","model":"m"}`),
	}
	if same[0].Print() != same[1].Print() || upload(t, caps.Videos, "prompt", "x", "input_reference", "@"+dot).Print() != upload(t, caps.Videos, "prompt", "x", "input_reference", "@"+dot).Print() {
		t.Error("the same request has two prints")
	}
	for _, r := range []*Request{
		read(t, caps.Videos, `{"model":"m","prompt":"A cat","seconds":5}`), read(t, caps.VideoEdits, `{"model":"m","prompt":"A cat","video":{"id":"video_1"}}`),
		read(t, caps.VideoEdits, `{"model":"m","prompt":"A cat","video":{"id":"video_2"}}`), read(t, caps.VideoExtensions, `{"model":"m","prompt":"A cat","video":{"id":"video_1"}}`),
	} {
		for _, o := range same {
			if o.Print() == r.Print() {
				t.Errorf("%+v looks like another", r)
			}
		}
		same = append(same, r)
	}
}

func TestWhatIsLoggedOfAVideoRequest(t *testing.T) {
	r := read(t, caps.Videos, `{"model":"m","prompt":"A cat","input_reference":"`+dotURL+`"}`)
	if b := string(r.Log()); !strings.Contains(b, "A cat") || strings.Contains(b, "base64") || !strings.Contains(b, "not kept") {
		t.Error(b)
	}
}

func FuzzClip(f *testing.F) {
	for _, kind := range []string{"vllm", "openrouter", "xai", "gemini", "sdcpp"} {
		f.Add(kind, []byte(`{"id":"a","request_id":"a","status":"completed","progress":1e99,"seconds":"4","video":{"url":"x"},"steps":[{"type":"model_output","content":[{"type":"video","data":"AAAA"}]}],"result":{"fps":0,"frame_count":1,"b64_json":"AAAA"},"errors":[1,"a",{}]}`))
	}
	f.Fuzz(func(t *testing.T, kind string, body []byte) {
		c, fail := ReadClip(kind, body, true)
		if (c == nil) == (fail == nil) {
			t.Fatal("neither an answer nor an error")
		}
		if c == nil {
			return
		}
		if c.Progress < 0 || c.Progress > 100 || !(c.Seconds >= 0 && c.Seconds < 1e6) || !(c.Cost >= 0 && c.Cost < 1e9) || (c.State == "failed") != (c.Fail != nil) {
			t.Errorf("%+v", c)
		}
		if _, err := json.Marshal(c.Size + c.ID + c.Type + c.Link); err != nil {
			t.Error(err)
		}
	})
}

func FuzzVideo(f *testing.F) {
	f.Add(byte(0), false, []byte(`{"model":"m","prompt":"a","seconds":"4","size":"1280x720","seed":1,"generate_audio":"x","input_reference":{"image_url":"data:image/png;base64,AAAA"}}`))
	f.Add(byte(1), false, []byte(`{"prompt":"a","video":{"id":"video_1"},"seconds":4}`))
	f.Add(byte(2), true, []byte("--b\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\na\r\n--b\r\nContent-Disposition: form-data; name=\"video\"\r\n\r\n{\"id\":\"a\"}\r\n--b--"))
	f.Fuzz(func(t *testing.T, s byte, isForm bool, body []byte) {
		kind := "application/json"
		if isForm {
			kind = "multipart/form-data; boundary=b"
		}
		r, fail := Read([]caps.Service{caps.Videos, caps.VideoEdits, caps.VideoExtensions}[s%3], kind, body)
		if fail != nil {
			return
		}
		r.Log()
		r.Missing(caps.Set{})
		for _, k := range []string{"openrouter", "xai", "gemini", "sdcpp", "vllm", "custom"} {
			for _, source := range []string{"", "its"} {
				if p, lacks := r.Write(Target{Kind: k, Model: "x", NoLinks: true, Source: source}); lacks == "" && len(join(p)) == 0 {
					t.Errorf("%s got nothing", k)
				}
			}
		}
	})
}
