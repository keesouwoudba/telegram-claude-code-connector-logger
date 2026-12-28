// A small Telegram bot between the owner of this laptop and Claude.
//
//	./bot                          starts it in the background
//	./bot status | stop            is it running? | ends it
//	./bot run                      the same in this terminal, to see what it does
//	./bot say "text"               Claude writes to you
//	./bot send [-m "text"] [-f] a.jpg b.mp4    Claude sends photos, videos and files. -f: as a file, in full quality
//	./bot wait                     Claude waits for your next messages and reads them
//	./bot mirror                   called by Claude Code itself (.claude/settings.local.json): what you write in the terminal,
//	                               every step of Claude (without a sound) and its answers also appear in Telegram, as long as
//	                               the bot runs. "stop" in Telegram ends that, /start begins it again
//
// The settings TELEGRAM_BOT_TOKEN and ALLOWED_USERS come from .env, here or one folder up. There is no open port: the bot asks
// Telegram for new messages, and only the people in ALLOWED_USERS are heard.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	// Everything it writes is only for the owner of this laptop
	syscall.Umask(0o077)
	if err := command(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(args []string) error {
	what := "start"
	if len(args) > 0 {
		what, args = args[0], args[1:]
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(self)
	switch what {
	case "stop":
		return stop(dir)
	case "status":
		if pid := running(dir); pid != 0 {
			fmt.Println("The bot is running, number", pid)
		} else {
			fmt.Println("The bot is not running")
		}
		return nil
	case "mirror":
		// A stopped bot also stops the mirror
		if running(dir) == 0 {
			return nil
		}
	case "start", "run", "say", "send", "wait":
	default:
		return errors.New(`Use: bot | bot status | bot stop | bot run | bot say "text" | bot send [-m "text"] [-f] files | bot wait`)
	}
	token, allowed, err := settings(filepath.Join(dir, ".env"), filepath.Join(dir, "..", ".env"))
	if err != nil {
		return err
	}
	b := &Bot{api: newAPI(token), dir: dir, allowed: allowed, pause: time.Second}
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer done()
	if (what == "say" || what == "send") && b.muted() {
		return errors.New(`Nothing is sent: the user has written "stop" in Telegram`)
	}
	switch what {
	case "start":
		return start(self, dir)
	case "run":
		return b.run(ctx)
	case "wait":
		return b.wait(ctx, os.Stdout)
	case "mirror":
		return b.mirror(ctx, os.Stdin)
	case "say":
		text := strings.Join(args, " ")
		if text == "-" {
			all, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			text = string(all)
		}
		if strings.TrimSpace(text) == "" {
			return errors.New("There is nothing to say")
		}
		return b.explain(b.api.say(ctx, allowed[0], urgent(text)))
	}
	flags := flag.NewFlagSet("send", flag.ContinueOnError)
	text := flags.String("m", "", "a text under the first file")
	original := flags.Bool("f", false, "as a file, in full quality")
	if err := flags.Parse(args); err != nil {
		return err
	}
	return b.explain(b.sendAll(ctx, flags.Args(), urgent(*text), *original))
}

// settings reads the first of these files that exists
func settings(files ...string) (token string, allowed []int64, err error) {
	for _, file := range files {
		text, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		values := map[string]string{}
		lines := bufio.NewScanner(bytes.NewReader(text))
		for lines.Scan() {
			name, value, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(lines.Text()), "export "), "=")
			if ok && !strings.HasPrefix(name, "#") {
				values[strings.TrimSpace(name)] = strings.Trim(strings.TrimSpace(value), `"'`)
			}
		}
		token = values["TELEGRAM_BOT_TOKEN"]
		if token == "" {
			return "", nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is missing in %s", file)
		}
		for one := range strings.SplitSeq(values["ALLOWED_USERS"], ",") {
			if one = strings.TrimSpace(one); one == "" {
				continue
			}
			id, err := strconv.ParseInt(one, 10, 64)
			if err != nil || id <= 0 {
				return "", nil, fmt.Errorf("ALLOWED_USERS in %s needs numbers, like @userinfobot shows them", file)
			}
			allowed = append(allowed, id)
		}
		if len(allowed) == 0 {
			// An empty list never means everybody
			return "", nil, fmt.Errorf("ALLOWED_USERS is missing in %s", file)
		}
		return token, allowed, nil
	}
	return "", nil, errors.New("There is no .env with TELEGRAM_BOT_TOKEN and ALLOWED_USERS")
}

// explain says what to do when the user has never opened the bot
func (b *Bot) explain(err error) error {
	if refusedWith(err, 400) && strings.Contains(err.Error(), "chat not found") || refusedWith(err, 403) {
		return errors.New("Open your bot in Telegram and press Start first. Before that it may not write to you")
	}
	return err
}

// Files with passwords or accounts never leave the laptop by mistake
func secret(path string) bool {
	path = strings.ToLower(path)
	name := filepath.Base(path)
	for _, start := range []string{".env", "id_", "credentials", ".netrc", ".npmrc", ".pgpass", ".git-credentials", "inbox.jsonl"} {
		if strings.HasPrefix(name, start) {
			return true
		}
	}
	for _, folder := range strings.Split(filepath.Dir(path), string(filepath.Separator)) {
		switch folder {
		case ".ssh", ".gnupg", ".aws", ".kube", ".docker", ".git":
			return true
		}
	}
	switch filepath.Ext(name) {
	case ".env", ".keystore", ".jks", ".pem", ".key", ".p12", ".pfx", ".kdbx", ".db", ".db-wal", ".db-shm", ".sqlite", ".sqlite3":
		return true
	}
	return false
}

func (b *Bot) sendAll(ctx context.Context, files []string, text string, original bool) error {
	if len(files) == 0 {
		return errors.New("Which files?")
	}
	for _, file := range files {
		// The folder counts too, and a link may have a harmless name
		whole, err := filepath.Abs(file)
		if err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(whole)
		if err != nil {
			return err
		}
		if secret(whole) || secret(real) {
			return fmt.Errorf("%s may hold secrets and is not sent", file)
		}
	}
	if len(split(text, 1024)) > 1 {
		// Too long to stand under a picture
		if err := b.api.say(ctx, b.allowed[0], text); err != nil {
			return err
		}
		text = ""
	}
	for _, file := range files {
		if err := b.api.send(ctx, b.allowed[0], file, text, original); err != nil {
			return err
		}
		text = ""
	}
	return nil
}

// ---------- running in the background ----------

// lock holds a file as long as this program runs. The number of the program stands in it.
func lock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	if err := errors.Join(f.Truncate(0), func() error { _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0); return err }()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// running gives the number of the bot that runs in this folder, or 0
func running(dir string) int {
	f, err := os.Open(filepath.Join(dir, "bot.lock"))
	if err != nil {
		return 0
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
		return 0
	}
	text, _ := io.ReadAll(io.LimitReader(f, 20))
	pid, _ := strconv.Atoi(string(text))
	return pid
}

func start(self, dir string) error {
	if pid := running(dir); pid != 0 {
		fmt.Println("The bot is already running, number", pid)
		return nil
	}
	logs, err := os.OpenFile(filepath.Join(dir, "bot.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logs.Close()
	// The bot says through this pipe how its start went
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	c := exec.Command(self, "run")
	c.Dir, c.Stdout, c.Stderr = dir, logs, logs
	c.ExtraFiles = []*os.File{write}
	c.Env = append(os.Environ(), "BOT_TELLS=3")
	// It goes on when this terminal is closed
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = c.Start()
	write.Close()
	if err != nil {
		return err
	}
	answer, _ := io.ReadAll(read)
	if !strings.HasPrefix(string(answer), "ok ") {
		if len(answer) == 0 {
			answer = []byte("It didn't start, see bot.log")
		}
		return errors.New(string(answer))
	}
	fmt.Printf("%s\nIt runs in the background, number %d. End it with: %s stop\n", answer[3:], c.Process.Pid, self)
	return c.Process.Release()
}

func stop(dir string) error {
	pid := running(dir)
	if pid == 0 {
		fmt.Println("The bot is not running")
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	for range 100 {
		if running(dir) == 0 {
			fmt.Println("The bot has stopped")
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("The bot doesn't stop")
}

func (b *Bot) run(ctx context.Context) error {
	tell := func(string) {}
	if os.Getenv("BOT_TELLS") == "3" {
		pipe := os.NewFile(3, "start")
		syscall.CloseOnExec(3)
		tell = func(text string) { io.WriteString(pipe, text); pipe.Close() }
	}
	err := func() error {
		held, err := lock(filepath.Join(b.dir, "bot.lock"))
		if err != nil {
			return errors.New("The bot is already running")
		}
		defer held.Close()
		if err := b.skip(); err != nil {
			return err
		}
		var me struct {
			Name string `json:"username"`
		}
		first, done := context.WithTimeout(ctx, 30*time.Second)
		defer done()
		if err := b.api.call(first, "getMe", struct{}{}, &me); err != nil {
			return err
		}
		ready := "@" + me.Name + " is ready."
		if err := b.explain(b.api.say(first, b.allowed[0], "I'm running. Write me anything, Claude gets it.")); err != nil {
			ready += " " + err.Error() + "."
		}
		log.Print(ready)
		tell("ok " + ready)
		tell = func(string) {}
		err = b.receive(ctx)
		log.Print("Stopped")
		return err
	}()
	if err != nil {
		log.Print(err)
		tell(err.Error())
	}
	return err
}

// ---------- Claude reads ----------

// wait gives out the next messages as soon as there are some, each as one line of JSON, and ends
func (b *Bot) wait(ctx context.Context, out io.Writer) error {
	held, err := lock(filepath.Join(b.dir, "wait.lock"))
	if err != nil {
		return errors.New("Somebody is already waiting")
	}
	defer held.Close()
	mark := filepath.Join(b.dir, "read.txt")
	text, _ := os.ReadFile(mark)
	from, _ := strconv.ParseInt(strings.TrimSpace(string(text)), 10, 64)
	for {
		entries, _, err := b.unread(from)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			// Several photos at once come as several messages
			if !sleep(ctx, 2*b.pause) {
				return nil
			}
			entries, next, err := b.unread(from)
			if err != nil {
				return err
			}
			for _, e := range entries {
				line, _ := json.Marshal(e)
				if _, err := fmt.Fprintln(out, string(line)); err != nil {
					return err
				}
			}
			if err := os.WriteFile(mark, []byte(strconv.FormatInt(next, 10)), 0o600); err != nil {
				return err
			}
			for _, e := range entries {
				if err := b.api.react(ctx, e.Chat, e.Message, "👌"); err != nil {
					break // only a nicety
				}
			}
			return nil
		}
		if !sleep(ctx, b.pause) {
			return nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
