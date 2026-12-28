package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

type fileRef struct {
	ID   string `json:"file_id"`
	Name string `json:"file_name"`
	Mime string `json:"mime_type"`
	Size int64  `json:"file_size"`
}

type message struct {
	ID   int64 `json:"message_id"`
	Date int64 `json:"date"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text      string    `json:"text"`
	Caption   string    `json:"caption"`
	Photo     []fileRef `json:"photo"`
	Video     *fileRef  `json:"video"`
	Note      *fileRef  `json:"video_note"`
	Animation *fileRef  `json:"animation"`
	Document  *fileRef  `json:"document"`
	Voice     *fileRef  `json:"voice"`
	Audio     *fileRef  `json:"audio"`
	Sticker   *struct {
		Emoji string `json:"emoji"`
	} `json:"sticker"`
	ReplyTo *message `json:"reply_to_message"`
	// Only there when somebody else has written it
	Origin json.RawMessage `json:"forward_origin"`
}

func (m *message) forwarded() bool { return len(m.Origin) > 0 }

type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
	Edited  *message `json:"edited_message"`
}

// Entry is one line of inbox.jsonl
type Entry struct {
	Update  int64    `json:"update"`
	Message int64    `json:"message"`
	Chat    int64    `json:"chat"`
	Time    string   `json:"time"`
	Text    string   `json:"text,omitempty"`
	Files   []string `json:"files,omitempty"`
	ReplyTo string   `json:"reply_to,omitempty"`
	Edited  bool     `json:"edited,omitempty"`
	Problem string   `json:"problem,omitempty"`
	// The text or the file comes from somebody else, so it's something to look at and no order
	Forwarded      bool `json:"forwarded,omitempty"`
	ReplyForwarded bool `json:"reply_to_forwarded,omitempty"`
}

// Bot receives what the allowed people write and keeps it in its folder
type Bot struct {
	api     *API
	dir     string
	allowed []int64
	pause   time.Duration // after the first failure, then longer and longer
}

const hello = `Hi! Everything you send here goes to Claude: text, photos, videos and files up to 20 MB.

👀 saved on the laptop
👌 Claude has read it`

func (b *Bot) inbox() string { return filepath.Join(b.dir, "inbox.jsonl") }

// receive runs until it is stopped, or until Telegram doesn't know the token any more
func (b *Bot) receive(ctx context.Context) error {
	next, err := b.next()
	if err != nil {
		return err
	}
	wait := b.pause
	for ctx.Err() == nil {
		var updates []update
		poll, done := context.WithTimeout(ctx, 75*time.Second)
		err := b.api.call(poll, "getUpdates", map[string]any{"offset": next, "timeout": 50, "allowed_updates": []string{"message", "edited_message"}}, &updates)
		done()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if refusedWith(err, http.StatusUnauthorized) {
				return errors.New("Telegram doesn't know this token (any more)")
			}
			if refusedWith(err, http.StatusConflict) {
				log.Print("Another program is using the same bot right now. Stop it, only one can receive messages")
			} else {
				log.Print(err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
			wait = min(wait*2, time.Minute)
			continue
		}
		wait = b.pause
		for _, u := range updates {
			if err := b.take(ctx, u); err != nil {
				// Stopped in the middle: it comes again at the next start
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			next = u.ID + 1
		}
	}
	return nil
}

// next is the number after the last message that is already in the inbox. Telegram forgets everything before it.
func (b *Bot) next() (int64, error) {
	f, err := os.Open(b.inbox())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var next int64
	lines := bufio.NewReader(f)
	for {
		line, err := lines.ReadBytes('\n')
		var e Entry
		if json.Unmarshal(line, &e) == nil {
			next = max(next, e.Update+1)
		}
		if err == io.EOF {
			return next, nil
		} else if err != nil {
			return 0, err
		}
	}
}

// wantsSilence: "stop" alone, or a short sentence about stopping the messages, like "you may stop the telegram messaging".
// A question, or "don't stop sending", is left to Claude
func wantsSilence(said string) bool {
	if said == "stop" || said == "/stop" {
		return true
	}
	words := strings.Fields(said)
	if len(words) > 9 || !slices.Contains(words, "stop") || strings.ContainsAny(said, "?'’") {
		return false
	}
	for _, no := range []string{"not", "dont", "never", "why", "when", "if", "how"} {
		if slices.Contains(words, no) {
			return false
		}
	}
	for _, about := range []string{"telegram", "messag", "sending", "writing"} {
		if strings.Contains(said, about) {
			return true
		}
	}
	return false
}

func (b *Bot) take(ctx context.Context, u update) error {
	m := u.Message
	if m == nil {
		m = u.Edited
	}
	// Only the allowed people, and only in the chat with the bot itself, never in a group
	if m == nil || m.Chat.Type != "private" || !slices.Contains(b.allowed, m.From.ID) {
		log.Print("Somebody else wrote to the bot. Ignored")
		return nil
	}
	said := strings.ToLower(strings.Trim(m.Text, " .!\n"))
	if m.forwarded() {
		said = ""
	}
	if wantsSilence(said) {
		// Counts at once, and Claude gets the message too
		if err := b.mute(true); err != nil {
			return err
		}
	}
	if said == "/start" {
		if err := b.mute(false); err != nil {
			return err
		}
		if err := b.api.say(ctx, m.Chat.ID, hello); err != nil {
			log.Print(err)
		}
		return nil
	}
	e := Entry{Update: u.ID, Message: m.ID, Chat: m.Chat.ID, Time: time.Unix(m.Date, 0).Format(time.DateTime), Text: m.Text + m.Caption, Edited: u.Edited != nil, Forwarded: m.forwarded()}
	if m.Sticker != nil {
		e.Text = "(sticker " + m.Sticker.Emoji + ")"
	}
	if m.ReplyTo != nil {
		e.ReplyTo = m.ReplyTo.Text + m.ReplyTo.Caption
		e.ReplyForwarded = m.ReplyTo.forwarded()
	}
	if folder, file := m.file(); file != nil {
		path, err := b.save(ctx, m, folder, file)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			e.Problem = err.Error()
		} else {
			e.Files = []string{path}
		}
	}
	if e.Text == "" && len(e.Files) == 0 && e.Problem == "" {
		e.Problem = "this kind of message can't be read, only text, photos, videos, voice and files"
	}
	if err := b.note(e); err != nil {
		return err
	}
	var err error
	if e.Problem != "" {
		err = b.api.say(ctx, m.Chat.ID, "That didn't work: "+e.Problem)
	} else {
		err = b.api.react(ctx, m.Chat.ID, m.ID, "👀")
	}
	if err != nil {
		log.Print(err)
	}
	return nil
}

// file is what is attached, and the folder it belongs to
func (m *message) file() (string, *fileRef) {
	named := func(f *fileRef, name string) *fileRef {
		if f.Name == "" {
			f.Name = name
		}
		return f
	}
	switch {
	case len(m.Photo) > 0:
		// The same picture in several sizes
		big := slices.MaxFunc(m.Photo, func(a, b fileRef) int { return int(a.Size - b.Size) })
		return "photos", named(&big, "photo.jpg")
	case m.Video != nil:
		return "videos", named(m.Video, "video.mp4")
	case m.Note != nil:
		return "videos", named(m.Note, "round.mp4")
	case m.Animation != nil:
		return "videos", named(m.Animation, "animation.mp4")
	case m.Voice != nil:
		return "files", named(m.Voice, "voice.ogg")
	case m.Audio != nil:
		return "files", named(m.Audio, "audio.mp3")
	case m.Document != nil:
		folder := "files"
		// Sent "as a file" to keep the full quality
		if strings.HasPrefix(m.Document.Mime, "image/") {
			folder = "photos"
		} else if strings.HasPrefix(m.Document.Mime, "video/") {
			folder = "videos"
		}
		return folder, named(m.Document, "file")
	}
	return "", nil
}

func (b *Bot) save(ctx context.Context, m *message, folder string, file *fileRef) (string, error) {
	if file.Size > mostFetched {
		return "", fmt.Errorf("the file has %d MB, and Telegram only gives bots files up to 20 MB", file.Size>>20)
	}
	dir := filepath.Join(b.dir, "files-from-user", folder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	to := filepath.Join(dir, fmt.Sprintf("%s_%d_%s", time.Unix(m.Date, 0).Format("2006-01-02_150405"), m.ID, safeName(file.Name)))
	var err error
	for n := range 3 {
		if _, err = b.api.fetch(ctx, file.ID, to); err == nil {
			return to, nil
		}
		log.Print(err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(b.pause * time.Duration(n+1)):
		}
	}
	return "", err
}

// safeName keeps letters, digits and a few signs. A name from outside never decides about the folder.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-", r) {
			return r
		}
		return '_'
	}, name)
	name = strings.TrimLeft(name, ".")
	if letters := []rune(name); len(letters) > 60 {
		// The end says what kind of file it is
		name = string(letters[len(letters)-60:])
	}
	if name == "" {
		return "file"
	}
	return name
}

func (b *Bot) note(e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(b.inbox(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Sync(), f.Close())
}

// unread gives the entries after byte `from`, and where the next ones will begin
func (b *Bot) unread(from int64) ([]Entry, int64, error) {
	f, err := os.Open(b.inbox())
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, from, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return nil, from, err
	} else if info.Size() < from {
		// Somebody has emptied the inbox
		from = 0
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, from, err
	}
	var out []Entry
	lines := bufio.NewReader(f)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			// The rest is a line that is just being written
			return out, from, nil
		}
		from += int64(len(line))
		var e Entry
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
	}
}
