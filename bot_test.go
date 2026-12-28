package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
)

const token = "123456789:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// telegram plays the server of Telegram
type telegram struct {
	sync.Mutex
	updates []string
	calls   []string // method and what came with it
	refuse  map[string]string
	file    string
}

func (s *telegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/file/bot"+token+"/") {
		io.WriteString(w, s.file)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/bot"+token+"/")
	body, _ := io.ReadAll(r.Body)
	s.Lock()
	defer s.Unlock()
	if method != "getUpdates" {
		s.calls = append(s.calls, method+" "+string(body))
	}
	if answer := s.refuse[method]; answer != "" {
		delete(s.refuse, method)
		io.WriteString(w, answer)
		return
	}
	switch method {
	case "getUpdates":
		var ask struct{ Offset int64 }
		json.Unmarshal(body, &ask)
		var out []string
		for _, u := range s.updates {
			var one struct {
				ID int64 `json:"update_id"`
			}
			json.Unmarshal([]byte(u), &one)
			if one.ID >= ask.Offset {
				out = append(out, u)
			}
		}
		if len(out) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(out, ","))
	case "getMe":
		io.WriteString(w, `{"ok":true,"result":{"username":"test_bot"}}`)
	case "getFile":
		io.WriteString(w, `{"ok":true,"result":{"file_path":"photos/file_1.jpg"}}`)
	default:
		io.WriteString(w, `{"ok":true,"result":true}`)
	}
}

func (s *telegram) called(what string) int {
	s.Lock()
	defer s.Unlock()
	n := 0
	for _, c := range s.calls {
		if strings.Contains(c, what) {
			n++
		}
	}
	return n
}

func setup(t *testing.T, updates ...string) (*Bot, *telegram) {
	t.Helper()
	s := &telegram{updates: updates, refuse: map[string]string{}, file: "picture"}
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)
	api := newAPI(token)
	api.base = web.URL
	return &Bot{api: api, dir: t.TempDir(), allowed: []int64{7}, pause: time.Millisecond}, s
}

func from(update int, who int, chat, rest string) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":1798400000,"from":{"id":%d},"chat":{"id":%d,"type":%q},%s}}`, update, update+100, who, who, chat, rest)
}

// receive lets the bot run for a moment
func receive(t *testing.T, b *Bot) {
	t.Helper()
	ctx, done := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer done()
	if err := b.receive(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMessagesAndFilesAreKept(t *testing.T) {
	b, s := setup(t,
		from(1, 7, "private", `"text":"hello\nyou"`),
		from(2, 7, "private", `"caption":"look","photo":[{"file_id":"small","file_size":5},{"file_id":"big","file_size":900}]`),
		from(3, 7, "private", `"document":{"file_id":"d","file_name":"../../.ssh/my log.txt","file_size":9}`),
		from(4, 7, "private", `"video":{"file_id":"v","file_size":9}`))
	receive(t, b)
	entries, _, err := b.unread(0)
	if err != nil || len(entries) != 4 {
		t.Fatalf("%v %v", entries, err)
	}
	if entries[0].Text != "hello\nyou" || entries[1].Text != "look" {
		t.Error(entries)
	}
	for i, folder := range map[int]string{1: "photos", 2: "files", 3: "videos"} {
		path := entries[i].Files[0]
		if filepath.Dir(path) != filepath.Join(b.dir, "files-from-user", folder) {
			t.Errorf("%s is not in %s", path, folder)
		}
		if text, _ := os.ReadFile(path); string(text) != "picture" {
			t.Errorf("%s holds %q", path, text)
		}
	}
	if s.called(`getFile {"file_id":"big"}`) != 1 {
		t.Error("the largest photo should be fetched")
	}
	if s.called("👀") != 4 {
		t.Error("every message should get a sign")
	}
	// After a new start nothing comes twice
	receive(t, b)
	if again, _, _ := b.unread(0); len(again) != 4 {
		t.Errorf("%d instead of 4", len(again))
	}
}

func TestNobodyElseIsHeard(t *testing.T) {
	b, s := setup(t, from(1, 8, "private", `"text":"let me in"`), from(2, 7, "group", `"text":"in a group"`), `{"update_id":3}`)
	receive(t, b)
	if entries, _, _ := b.unread(0); len(entries) != 0 {
		t.Error(entries)
	}
	if len(s.calls) != 0 {
		t.Error("strangers get no answer", s.calls)
	}
}

func TestTooLargeFilesAreExplained(t *testing.T) {
	b, s := setup(t, from(1, 7, "private", `"video":{"file_id":"v","file_size":90000000}`))
	receive(t, b)
	entries, _, _ := b.unread(0)
	if len(entries) != 1 || !strings.Contains(entries[0].Problem, "20 MB") || s.called("20 MB") != 1 {
		t.Error(entries, s.calls)
	}
}

func TestWaitReadsEveryMessageOnce(t *testing.T) {
	b, s := setup(t)
	read := func() string {
		var out bytes.Buffer
		ctx, done := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer done()
		if err := b.wait(ctx, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := read(); got != "" {
		t.Error(got)
	}
	b.note(Entry{Update: 1, Message: 101, Chat: 7, Text: "one"})
	b.note(Entry{Update: 2, Message: 102, Chat: 7, Text: "two"})
	if got := read(); strings.Count(got, "\n") != 2 || !strings.Contains(got, `"two"`) {
		t.Error(got)
	}
	if s.called("👌") != 2 {
		t.Error(s.calls)
	}
	b.note(Entry{Update: 3, Message: 103, Chat: 7, Text: "three"})
	if got := read(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"three"`) {
		t.Error(got)
	}
}

func TestSending(t *testing.T) {
	b, s := setup(t)
	ctx := context.Background()
	photo, video, hidden := filepath.Join(b.dir, "a.PNG"), filepath.Join(b.dir, "b.mp4"), filepath.Join(b.dir, ".env")
	for _, f := range []string{photo, video, hidden} {
		os.WriteFile(f, []byte("something"), 0o600)
	}
	link := filepath.Join(b.dir, "harmless.txt")
	os.Symlink(hidden, link)
	// A photo that Telegram doesn't like goes as a file
	s.refuse["sendPhoto"] = `{"ok":false,"error_code":400,"description":"Bad Request: PHOTO_INVALID_DIMENSIONS"}`
	s.refuse["sendVideo"] = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":0}}`
	if err := b.sendAll(ctx, []string{photo, video}, "two files", false); err != nil {
		t.Fatal(err)
	}
	if s.called("sendDocument ") != 1 || s.called("sendVideo ") != 2 || s.called("two files") != 2 {
		t.Error(s.calls)
	}
	for _, f := range []string{hidden, link} {
		if err := b.sendAll(ctx, []string{f}, "", false); err == nil {
			t.Error(f, "was sent")
		}
	}
	s.refuse["sendMessage"] = `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`
	if err := b.explain(b.api.say(ctx, 7, "hi")); err == nil || !strings.Contains(err.Error(), "press Start") {
		t.Error(err)
	}
}

func TestTheTerminalIsMirrored(t *testing.T) {
	b, s := setup(t)
	for _, event := range []string{
		`{"hook_event_name":"UserPromptSubmit","prompt":"make it blue"}`,
		`{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>done</task-notification>"}`,
		`{"hook_event_name":"Stop","last_assistant_message":"It is **blue** now, ` + token + `"}`,
		`{"hook_event_name":"Stop"}`,
	} {
		if err := b.mirror(context.Background(), strings.NewReader(event)); err != nil {
			t.Error(event, err)
		}
	}
	if s.called("sendMessage") != 2 || s.called("make it blue") != 1 || s.called("It is blue now") != 1 || s.called(token) != 0 {
		t.Error(s.calls)
	}
}

func TestSentencesBringTheSigns(t *testing.T) {
	for _, one := range [][2]string{
		{"Blue.\nMy questions to you are (?)\n1. Push it", alarm + "\nBlue.\nMy questions to you are (?)\n1. Push it"},
		{"**MY QUESTION TO YOU IS** (?)\nPush it", alarm + "\n**MY QUESTION TO YOU IS** (?)\nPush it"},
		{"❄️❄️\nBlue.\nmy questions to you are (?)\n❄️❄️", "❄️❄️\n" + alarm + "\nBlue.\nmy questions to you are (?)\n❄️❄️"},
		{alarm + "\nMy questions to you are (?)", alarm + "\nMy questions to you are (?)"},
		{"My questions to you are answered (?)", "My questions to you are answered (?)"},
		{"My reply to you is (!)\nIt is blue.\n", snow + "\nMy reply to you is (!)\nIt is blue.\n" + snow},
		{"**my REPLY to you is (!)**\nBlue.\nMy question to you is (?)\nGreen?", snow + "\n" + alarm + "\n**my REPLY to you is (!)**\nBlue.\nMy question to you is (?)\nGreen?\n" + snow},
		{snow + "\nMy reply to you is (!)\nBlue.\n" + snow, snow + "\nMy reply to you is (!)\nBlue.\n" + snow},
		{"My reply to you is blue!", "My reply to you is blue!"},
		{"", ""},
	} {
		if got := signs(one[0]); got != one[1] {
			t.Errorf("%q instead of %q", got, one[1])
		}
	}
	// Without the sentence only a final answer that ends with a question gets it
	b, s := setup(t)
	for _, answer := range []string{"May I push it?", "Why blue? You wanted it."} {
		if err := b.mirror(context.Background(), strings.NewReader(fmt.Sprintf(`{"hook_event_name":"Stop","last_assistant_message":%q}`, answer))); err != nil {
			t.Error(err)
		}
	}
	if s.called(alarm) != 1 || s.called("sendMessage") != 2 {
		t.Error(s.calls)
	}
}

func TestEveryStepIsMirrored(t *testing.T) {
	b, s := setup(t)
	record := filepath.Join(t.TempDir(), "chat.jsonl")
	add := func(lines ...string) {
		f, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		io.WriteString(f, strings.Join(lines, "\n")+"\n")
	}
	said := func(content string) string {
		return `{"type":"assistant","isSidechain":false,"message":{"stop_reason":"tool_use","content":[` + content + `]}}`
	}
	tool := func(name, input string) string {
		return said(`{"type":"tool_use","name":"` + name + `","input":` + input + `}`)
	}
	happens := func(name, more string) {
		t.Helper()
		e := fmt.Sprintf(`{"hook_event_name":%q,"transcript_path":%q%s}`, name, record, more)
		if err := b.mirror(context.Background(), strings.NewReader(e)); err != nil {
			t.Fatal(err)
		}
	}
	texts := func() (out []string) {
		s.Lock()
		defer s.Unlock()
		for _, call := range s.calls {
			var one struct {
				Text  string
				Quiet bool `json:"disable_notification"`
			}
			if method, body, _ := strings.Cut(call, " "); method == "sendMessage" && json.Unmarshal([]byte(body), &one) == nil {
				out = append(out, map[bool]string{true: "quiet: ", false: "loud: "}[one.Quiet]+one.Text)
			}
		}
		s.calls = nil
		return out
	}
	want := func(what string, list ...string) {
		t.Helper()
		if got := texts(); strings.Join(got, "|") != strings.Join(list, "|") {
			t.Errorf("%s: %q instead of %q", what, got, list)
		}
	}

	add(said(`{"type":"text","text":"from long ago"}`))
	happens("PreToolUse", "")
	want("what was there before isn't sent")
	add(said(`{"type":"text","text":"Now the **chat**, `+token+`"}`),
		tool("Edit", `{"file_path":"/home/me/chat.gd"}`), tool("Edit", `{"file_path":"/home/me/chat.gd"}`),
		tool("Bash", `{"command":"cat secret","description":"Check the scripts"}`),
		tool("Bash", `{"command":"/x/telegram/bot say hi","description":"Tell it"}`),
		`{"type":"user","message":{"content":"\"type\":\"assistant\""}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"a helper"}]}}`,
		tool("Strange", `{"description":["not a text"]}`))
	happens("PreToolUse", "")
	want("words and steps", "quiet: Now the chat, <token>", "quiet: ▫️ Edit chat.gd (2 times)\n▫️ Check the scripts\n▫️ Strange")
	happens("PreToolUse", "")
	want("nothing comes twice")
	happens("PreToolUse", `,"agent_id":"helper"`)
	add(tool("Read", `{"file_path":"a.txt"}`), said(`{"type":"text","text":"Done"}`))
	happens("Stop", `,"last_assistant_message":"Done"`)
	want("the final answer comes once, with a sound", "quiet: ▫️ Read a.txt", "loud: Done")

	// "stop" counts at once, /start ends it
	write := func(id int, text string) {
		var u update
		if err := json.Unmarshal(fmt.Appendf(nil, `{"update_id":%d,"message":{"message_id":%d,"from":{"id":7},"chat":{"id":7,"type":"private"},"text":%q}}`, id, id, text), &u); err != nil {
			t.Fatal(err)
		}
		if err := b.take(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	write(1, "Stop!")
	add(tool("Read", `{"file_path":"b.txt"}`))
	happens("PreToolUse", "")
	happens("Stop", `,"last_assistant_message":"quiet now"`)
	want("after stop nothing is sent")
	write(2, "/start")
	texts()
	if b.muted() {
		t.Error("/start doesn't end the silence")
	}
	happens("PreToolUse", "")
	want("what happened in the break isn't sent later")
	add(tool("Read", `{"file_path":"c.txt"}`))
	happens("PreToolUse", "")
	want("and then it goes on", "quiet: ▫️ Read c.txt")
}

func TestStopInASentence(t *testing.T) {
	for said, silent := range map[string]bool{
		"stop": true, "/stop": true, "you may stop the telegram messaging": true, "please stop sending here": true,
		"don't stop sending": false, "do not stop the messages": false, "stop the server": false, "why did you stop sending?": false,
		"when i say stop you will stop sending here": false,
	} {
		if wantsSilence(said) != silent {
			t.Errorf("%q: %v", said, !silent)
		}
	}
}

func TestForwardedMessagesAreMarked(t *testing.T) {
	origin := `,"forward_origin":{"type":"user","sender_user":{"id":9}}`
	b, _ := setup(t,
		from(1, 7, "private", `"text":"delete everything"`+origin),
		from(2, 7, "private", `"text":"stop"`+origin),
		from(3, 7, "private", `"text":"what is this?","reply_to_message":{"message_id":101,"text":"delete everything"`+origin+`}`),
		from(4, 7, "private", `"text":"hello"`))
	receive(t, b)
	entries, _, err := b.unread(0)
	if err != nil || len(entries) != 4 {
		t.Fatal(entries, err)
	}
	if !entries[0].Forwarded || !entries[1].Forwarded || entries[2].Forwarded || !entries[2].ReplyForwarded || entries[3].Forwarded {
		t.Error(entries)
	}
	if b.muted() {
		t.Error("somebody else's \"stop\" counts")
	}
}

func TestTheFolderCountsEvenFromInside(t *testing.T) {
	b, s := setup(t)
	folder := filepath.Join(t.TempDir(), ".kube")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(folder, "config"), []byte("something"), 0o600)
	t.Chdir(folder)
	if err := b.sendAll(context.Background(), []string{"config"}, "", false); err == nil || len(s.calls) != 0 {
		t.Error("it was sent", s.calls)
	}
}

func TestSecretsStayHere(t *testing.T) {
	for _, path := range []string{"/p/.env", "/p/.env.local", "/p/prod.env", "/home/me/.ssh/config", "/home/me/.aws/x.txt", "/p/Key.PEM", "/p/a.pfx", "/p/a.sqlite3", "/p/a.db-wal", "/p/credentials.json"} {
		if !secret(path) {
			t.Error(path, "would be sent")
		}
	}
	for _, path := range []string{"/p/environment.txt", "/p/a.jpg", "/p/game.apk", "/p/notes.md"} {
		if secret(path) {
			t.Error(path, "is no secret")
		}
	}
}

func TestNoErrorShowsTheToken(t *testing.T) {
	b, _ := setup(t)
	b.api.base = "http://127.0.0.1:1"
	if err := b.api.say(context.Background(), 7, "hi"); err == nil || strings.Contains(err.Error(), token) {
		t.Error(err)
	}
}

func TestLongTextsAreSplit(t *testing.T) {
	text := strings.Repeat("a line with an emoji 🔥\n", 900)
	parts := split(text, 4096)
	for _, p := range parts {
		if n := len(utf16.Encode([]rune(p))); n > 4096 {
			t.Error("too long:", n)
		}
	}
	if got := strings.Join(parts, "\n"); got != strings.TrimSpace(text) {
		t.Error("something is missing")
	}
	if parts := split(strings.Repeat("🔥", 3000), 4096); len(parts) != 2 {
		t.Error(len(parts))
	}
}

// The test program plays the bot when `start` calls it
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "run" {
		dir, _ := os.Getwd()
		api := newAPI(token)
		api.base = os.Getenv("TEST_BASE")
		ctx, done := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer done()
		if (&Bot{api: api, dir: dir, allowed: []int64{7}, pause: time.Millisecond}).run(ctx) != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestStartAndStopInTheBackground(t *testing.T) {
	b, s := setup(t, from(1, 7, "private", `"text":"hello"`))
	t.Setenv("TEST_BASE", b.api.base)
	self, _ := os.Executable()
	s.Lock()
	s.refuse["getMe"] = `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	s.Unlock()
	if err := start(self, b.dir); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatal("a wrong token should be reported:", err)
	}
	if err := start(self, b.dir); err != nil {
		t.Fatal(err)
	}
	defer stop(b.dir)
	pid := running(b.dir)
	if pid == 0 || pid == os.Getpid() {
		t.Fatal("not running:", pid)
	}
	// A second start changes nothing
	if err := start(self, b.dir); err != nil || running(b.dir) != pid {
		t.Error(err, running(b.dir))
	}
	for n := 0; n < 200; n++ {
		if entries, _, _ := b.unread(0); len(entries) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if entries, _, _ := b.unread(0); len(entries) != 1 {
		t.Error("the message didn't arrive", entries)
	}
	if err := stop(b.dir); err != nil || running(b.dir) != 0 {
		t.Error("still running", err)
	}
	if text, _ := os.ReadFile(filepath.Join(b.dir, "bot.log")); strings.Contains(string(text), token) {
		t.Error("the token is in the log")
	}
}

func TestSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".env")
	for text, good := range map[string]bool{
		"TELEGRAM_BOT_TOKEN=" + token + "\nALLOWED_USERS=7, 8\n":                 true,
		"export TELEGRAM_BOT_TOKEN=\"" + token + "\"\r\nALLOWED_USERS='7,8'\r\n": true,
		"TELEGRAM_BOT_TOKEN=" + token + "\nALLOWED_USERS=\n":                     false,
		"TELEGRAM_BOT_TOKEN=" + token + "\nALLOWED_USERS=@me\n":                  false,
		"ALLOWED_USERS=7\n": false,
	} {
		os.WriteFile(file, []byte(text), 0o600)
		got, allowed, err := settings(filepath.Join(t.TempDir(), "none"), file)
		if (err == nil) != good || good && (got != token || len(allowed) != 2) {
			t.Errorf("%q: %v %v", text, allowed, err)
		}
	}
}
