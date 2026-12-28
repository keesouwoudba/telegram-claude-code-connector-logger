package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// After a long time without internet only the newest steps are sent
const mostSteps = 20

// event is what Claude Code tells its hooks
type event struct {
	Name   string `json:"hook_event_name"`
	Record string `json:"transcript_path"`
	Agent  string `json:"agent_id"`
	Prompt string `json:"prompt"`
	Answer string `json:"last_assistant_message"`
}

// place is how far a chat's record has been read
type place struct {
	Offset int64  `json:"offset"`
	Final  string `json:"final"`
}

// mirror gets one event of Claude Code as JSON. What was typed in the terminal and Claude's final answers come with a sound,
// everything Claude does in between comes without one.
func (b *Bot) mirror(ctx context.Context, in io.Reader) error {
	var e event
	if err := json.NewDecoder(in).Decode(&e); err != nil {
		return err
	}
	if b.muted() || e.Agent != "" {
		return nil
	}
	important := e.Name == "UserPromptSubmit" || e.Name == "Stop"
	held, err := b.turn(ctx, important)
	if held == nil {
		// Another call is sending the steps right now and takes the new ones along
		return err
	}
	defer held.Close()
	if err := b.steps(ctx, e); err != nil {
		return err
	}
	switch e.Name {
	case "UserPromptSubmit":
		// Claude Code also reports finished programs this way. Nobody has typed those
		if strings.TrimSpace(e.Prompt) != "" && !strings.Contains(e.Prompt, "<task-notification>") {
			return b.tell(ctx, "💻 "+e.Prompt, false)
		}
	case "Stop":
		answer := signs(e.Answer)
		// Claude forgot the sentence, but waits for the user all the same
		if strings.HasSuffix(strings.TrimRight(answer, " \n\t*_`)\"”"), "?") && !strings.Contains(answer, alarm) {
			answer = alarm + "\n" + answer
		}
		return b.tell(ctx, answer, false)
	}
	return nil
}

const (
	alarm = "🚨🚨🚨"
	snow  = "❄️❄️❄️❄️❄️❄️"
)

// Two sentences that Claude writes bring the signs: one stands above everything it needs from the user, one above its answer to
// a message from Telegram
var (
	asks    = regexp.MustCompile(`(?i)\bmy questions? to you (are|is)[\s*]*\(\?\)`)
	answers = regexp.MustCompile(`(?i)\bmy (reply|replies) to you (are|is)[\s*]*\(!\)`)
)

// signs puts the alarm on top of what Claude needs, and wraps an answer in snow. With both, the snow is outside
func signs(text string) string {
	asking := asks.MatchString(text) && !strings.Contains(text, alarm)
	if answers.MatchString(text) && !strings.Contains(text, snow) {
		text = strings.TrimSpace(text)
		if asking {
			text = alarm + "\n" + text
		}
		return snow + "\n" + text + "\n" + snow
	}
	if !asking {
		return text
	}
	if first, rest, more := strings.Cut(text, "\n"); more && strings.HasPrefix(first, "❄") {
		return first + "\n" + alarm + "\n" + rest
	}
	return alarm + "\n" + text
}

func (b *Bot) tell(ctx context.Context, text string, quiet bool) error {
	// Telegram would show these signs as they are
	text = strings.ReplaceAll(strings.ReplaceAll(text, "**", ""), b.api.token, "<token>")
	return b.api.write(ctx, b.allowed[0], text, quiet)
}

// turn makes sure that only one call sends at a time, so everything arrives in the right order
func (b *Bot) turn(ctx context.Context, wait bool) (*os.File, error) {
	for {
		held, err := lock(filepath.Join(b.dir, "steps.lock"))
		if err == nil {
			return held, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		if !wait || !sleep(ctx, b.pause/5) {
			return nil, nil
		}
	}
}

// ---------- stop and go ----------

func (b *Bot) muted() bool {
	_, err := os.Stat(filepath.Join(b.dir, "muted"))
	return err == nil
}

func (b *Bot) mute(on bool) error {
	path := filepath.Join(b.dir, "muted")
	if on {
		return os.WriteFile(path, nil, 0o600)
	}
	if err := b.skip(); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// skip: what happened during a break stays on the laptop. An unknown chat begins at its end
func (b *Bot) skip() error {
	if err := os.Remove(filepath.Join(b.dir, "steps.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---------- the record of the chat ----------

// steps sends everything new in the record of this chat
func (b *Bot) steps(ctx context.Context, e event) error {
	if e.Record == "" {
		return nil
	}
	file := filepath.Join(b.dir, "steps.json")
	places := map[string]place{}
	if text, err := os.ReadFile(file); err == nil {
		// A damaged file only means starting at the end again
		_ = json.Unmarshal(text, &places)
	}
	keep := func(p place) error {
		// Only this chat counts, old ones may be forgotten
		text, err := json.Marshal(map[string]place{e.Record: p})
		if err != nil {
			return err
		}
		return os.WriteFile(file, text, 0o600)
	}
	f, err := os.Open(e.Record)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	at, known := places[e.Record]
	if !known || at.Offset > info.Size() {
		return keep(place{Offset: info.Size()})
	}
	if e.Name == "Stop" {
		at.Final = strings.TrimSpace(e.Answer)
	}
	for tries := 0; ; {
		texts, next, err := news(f, at)
		if err != nil {
			return err
		}
		if next == at.Offset {
			// The record is sometimes written a moment after the event
			if tries++; tries > 1 || !sleep(ctx, b.pause) {
				return keep(at)
			}
			continue
		}
		if len(texts) > mostSteps {
			texts = texts[len(texts)-mostSteps:]
		}
		for _, text := range texts {
			if b.muted() {
				break
			}
			if err := b.tell(ctx, text, true); err != nil {
				return err
			}
		}
		at.Offset = next
		if err := keep(at); err != nil {
			return err
		}
	}
}

// news reads the complete lines after this place. Claude's words are one text each, steps in between are one line each in one text
func news(f io.ReadSeeker, from place) (texts []string, next int64, err error) {
	next = from.Offset
	if _, err := f.Seek(next, io.SeekStart); err != nil {
		return nil, next, err
	}
	var lines []string
	last, times := "", 0
	flush := func() {
		if len(lines) > 0 {
			texts = append(texts, strings.Join(lines, "\n"))
		}
		lines, last, times = nil, "", 0
	}
	in := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := in.ReadBytes('\n')
		if err == io.EOF {
			flush()
			return texts, next, nil
		} else if err != nil {
			return nil, from.Offset, err
		}
		next += int64(len(line))
		// Results can have many megabytes and don't matter here
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) {
			continue
		}
		for _, one := range blocks(line) {
			text := strings.TrimSpace(one.Text)
			switch {
			// The final answer comes with a sound, together with its own event
			case one.Kind == "text" && text != "" && text != from.Final && !one.final:
				flush()
				texts = append(texts, text)
			case one.Kind == "tool_use":
				step := one.step()
				if step == "" {
					continue
				}
				if step == last {
					times++
					lines[len(lines)-1] = fmt.Sprintf("▫️ %s (%d times)", step, times)
				} else {
					last, times = step, 1
					lines = append(lines, "▫️ "+step)
				}
			}
		}
	}
}

type block struct {
	Kind  string `json:"type"`
	Text  string `json:"text"`
	Tool  string `json:"name"`
	Input struct {
		About   string `json:"description"`
		Command string `json:"command"`
		File    string `json:"file_path"`
		Query   string `json:"query"`
		Skill   string `json:"skill"`
	} `json:"input"`
	final bool
}

func blocks(line []byte) []block {
	var entry struct {
		Type    string `json:"type"`
		Side    bool   `json:"isSidechain"`
		Message struct {
			Why     string            `json:"stop_reason"`
			Content []json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || entry.Side {
		return nil
	}
	var out []block
	for _, raw := range entry.Message.Content {
		var one block
		// Another tool may use the same words for something else, then only its name is known
		if err := json.Unmarshal(raw, &one); err != nil && one.Kind == "" {
			continue
		}
		one.final = entry.Message.Why == "end_turn"
		out = append(out, one)
	}
	return out
}

// step says in a few words what is being done. Never the command itself, it can be long and hold private things
func (b block) step() string {
	in := b.Input
	name := filepath.Base(in.File)
	switch b.Tool {
	case "Bash":
		// Talking to Telegram is no step
		if strings.Contains(in.Command, "telegram/bot say") || strings.Contains(in.Command, "telegram/bot wait") {
			return ""
		}
	case "Edit", "NotebookEdit":
		return "Edit " + name
	case "Write":
		return "Write " + name
	case "Read":
		return "Read " + name
	case "WebSearch":
		return "Search the web: " + in.Query
	case "Skill":
		return "Use the skill " + in.Skill
	case "TaskStop":
		return "Stop a program that runs in the background"
	case "ToolSearch":
		return ""
	}
	if about := strings.TrimSpace(in.About); about != "" {
		return about
	}
	return b.Tool
}
