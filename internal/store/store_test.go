package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

var master = bytes.Repeat([]byte{7}, 32)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, master)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addEndpoint(e *Edit) error {
	e.Endpoints = append(e.Endpoints, Endpoint{ID: "ep1", Name: "One", BaseURL: "http://one/v1", Formats: []dialect.Format{dialect.Chat}, Auth: "bearer", Enabled: true})
	m := Member{ID: "m1", EndpointID: "ep1", Model: "x", Enabled: true, Override: caps.Set{}}
	m.Override.Put("context_window", 4096, caps.Override)
	e.Models = append(e.Models, LogicalModel{ID: "coder", Placement: InOrder, Stickiness: WhileCached, Members: []Member{m}})
	e.SetSecret("ep1", "sk-very-secret-value")
	return nil
}

func TestSecretsStayOutOfFilesAndSettings(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if err := s.Update("admin", "add", "One", addEndpoint); err != nil {
		t.Fatal(err)
	}
	if s.Secret("ep1") != "sk-very-secret-value" || s.Snapshot().Endpoints[0].Hint != "…alue" {
		t.Fatalf("secret %q hint %q", s.Secret("ep1"), s.Snapshot().Endpoints[0].Hint)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("very-secret")) {
			t.Fatalf("the credential is readable in %s", f)
		}
	}
	s.Close()

	again := open(t, dir)
	if again.Secret("ep1") != "sk-very-secret-value" {
		t.Fatal("the credential was lost")
	}
	if n, _ := again.Snapshot().Models[0].Members[0].Caps().Int("context_window"); n != 4096 {
		t.Fatal("the override was lost")
	}
	if err := again.Update("admin", "remove", "One", func(e *Edit) error { e.Endpoints, e.Models = nil, nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if again.Secret("ep1") != "" {
		t.Fatal("the credential outlived its endpoint")
	}
}

func TestWrongMasterKey(t *testing.T) {
	dir := t.TempDir()
	open(t, dir).Close()
	if _, err := Open(dir, bytes.Repeat([]byte{8}, 32)); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("got %v", err)
	}
}

func TestBadChangeKeepsTheOldSettings(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.Update("admin", "add", "One", addEndpoint); err != nil {
		t.Fatal(err)
	}
	before := s.Snapshot()
	for name, change := range map[string]func(*Edit) error{
		"missing endpoint": func(e *Edit) error { e.Endpoints = nil; return nil },
		"name used twice":  func(e *Edit) error { e.Models = append(e.Models, e.Models[0]); return nil },
		"bad address":      func(e *Edit) error { e.Endpoints[0].BaseURL = "file:///etc/passwd"; return nil },
		"header injection": func(e *Edit) error { e.Endpoints[0].Headers = map[string]string{"a": "b\r\nc: d"}; return nil },
		"refused":          func(e *Edit) error { e.SetSecret("ep1", "other"); return errors.New("no") },
	} {
		if err := s.Update("admin", "x", "", change); err == nil {
			t.Errorf("%s was accepted", name)
		}
		if s.Snapshot() != before || s.Secret("ep1") != "sk-very-secret-value" {
			t.Fatalf("%s changed the live settings", name)
		}
	}
}

func TestDatabaseFaultDoesNotStopReads(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.Update("admin", "add", "One", addEndpoint); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	if s.Snapshot().Model("coder") == nil || s.Secret("ep1") == "" {
		t.Fatal("settings disappeared with the database")
	}
	if err := s.Update("admin", "x", "", func(e *Edit) error { e.Models = nil; return nil }); err == nil || s.Snapshot().Model("coder") == nil {
		t.Fatalf("a change that could not be saved went live (%v)", err)
	}
}

func TestKeys(t *testing.T) {
	plain, k := NewKey("laptop")
	if !strings.HasPrefix(plain, "d2_") || len(plain) != 46 || strings.Contains(k.Hash+k.Hint, plain[8:40]) || HashKey(plain) != k.Hash {
		t.Fatalf("%q %+v", plain, k)
	}
	now := time.Now()
	past := now.Add(-time.Second)
	if !k.Active(now) || (&APIKey{Revoked: &past}).Active(now) || (&APIKey{Expires: &past}).Active(now) {
		t.Fatal("wrong idea of which keys are active")
	}
}

func TestRepliesBelongToOneKey(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.SaveReply("resp_1", "key_a", []byte("private words"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Reply("resp_1", "key_a"); err != nil || string(b) != "private words" {
		t.Fatalf("%q %v", b, err)
	}
	if b, _ := s.Reply("resp_1", "key_b"); b != nil {
		t.Fatal("another key read the reply")
	}
	_ = s.SaveReply("resp_2", "key_a", []byte("x"), -time.Second)
	if b, _ := s.Reply("resp_2", "key_a"); b != nil {
		t.Fatal("an expired reply was returned")
	}
}

func TestMasterKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k", "master.key")
	a, err := MasterKey(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := MasterKey(p)
	if err != nil || !bytes.Equal(a, b) || len(a) != 32 {
		t.Fatalf("%v", err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestLoginOfClaudeCodeStaysWithAnthropic(t *testing.T) {
	good := func() Endpoint {
		return Endpoint{ID: "p", Name: "Plan", Kind: ClaudeCode, BaseURL: ClaudeCodeURL, Formats: []dialect.Format{dialect.Messages}, Auth: AgentLogin, Enabled: true}
	}
	check := func(e Endpoint) error { c := Default(); c.Endpoints = []Endpoint{e}; return c.Validate() }
	if err := check(good()); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(*Endpoint){
		"another address": func(e *Endpoint) { e.BaseURL = "https://api.anthropic.com.example.com/v1" },
		"no encryption":   func(e *Endpoint) { e.BaseURL = "http://api.anthropic.com/v1" },
		"another kind":    func(e *Endpoint) { e.Kind = "custom" },
		"another sign-in": func(e *Endpoint) { e.Auth = "bearer" },
		"another format":  func(e *Endpoint) { e.Formats = []dialect.Format{dialect.Messages, dialect.Chat} },
		"a stored secret": func(e *Endpoint) { e.Hint = "sk-…1234" },
		"extra headers":   func(e *Endpoint) { e.Headers = map[string]string{"X-Team": "a"} },
		"a cache group":   func(e *Endpoint) { e.CacheGroup = "g" },
	} {
		e := good()
		if spoil(&e); check(e) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestTypesOfModels(t *testing.T) {
	good := func() *Config {
		c := Default()
		c.Endpoints = []Endpoint{
			{ID: "e", Name: "own", Kind: "llamacpp", BaseURL: "http://x/v1", Auth: "none", Services: []caps.Service{caps.Embeddings}},
			{ID: "p", Name: "plan", Kind: ClaudeCode, BaseURL: ClaudeCodeURL, Formats: []dialect.Format{dialect.Messages}, Auth: AgentLogin},
		}
		c.Models = []LogicalModel{{ID: "embed", Type: caps.Embedding, Placement: InOrder, Stickiness: NotSticky, Members: []Member{{ID: "m", EndpointID: "e", Model: "bge"}}}}
		return c
	}
	if err := good().Validate(); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(*Config){
		"offers no language API":      func(c *Config) { c.Models[0].Type = caps.Language },
		"not a known type":            func(c *Config) { c.Models[0].Type = "smell" },
		"only serves language models": func(c *Config) { c.Models[0].Members[0].EndpointID = "p" },
		"offers nothing":              func(c *Config) { c.Endpoints[0].Services = nil },
		"is not a known service":      func(c *Config) { c.Endpoints[0].Services = []caps.Service{"laundry"} },
	} {
		c := good()
		change(c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}
