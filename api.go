package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Bots may fetch files up to 20 MB, send photos up to 10 MB and everything else up to 50 MB. These are the limits of Telegram
const (
	mostFetched = 20 << 20
	mostPhoto   = 10 << 20
	mostSent    = 50 << 20
)

// API talks to Telegram. The token is a part of every address, so no error may show an address as it is.
type API struct {
	base  string
	token string
	http  *http.Client
}

func newAPI(token string) *API {
	return &API{base: "https://api.telegram.org", token: token, http: &http.Client{}}
}

// Refused is an answer of Telegram that says no
type Refused struct {
	Code  int
	Text  string
	After int
}

func (r *Refused) Error() string { return fmt.Sprintf("Telegram says: %s (%d)", r.Text, r.Code) }

func refusedWith(err error, code int) bool {
	var r *Refused
	return errors.As(err, &r) && r.Code == code
}

func (a *API) clean(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(strings.ReplaceAll(err.Error(), a.token, "<token>"))
}

func (a *API) do(ctx context.Context, method, kind string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/bot"+a.token+"/"+method, body)
	if err != nil {
		return a.clean(err)
	}
	req.Header.Set("Content-Type", kind)
	res, err := a.http.Do(req)
	if err != nil {
		return a.clean(err)
	}
	defer res.Body.Close()
	var answer struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		Code        int             `json:"error_code"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&answer); err != nil {
		return fmt.Errorf("no proper answer from Telegram (%d)", res.StatusCode)
	}
	if !answer.OK {
		return &Refused{Code: answer.Code, Text: answer.Description, After: answer.Parameters.RetryAfter}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer.Result, out)
}

// patient tries again when Telegram asks for a pause
func patient(ctx context.Context, try func() error) error {
	for n := 0; ; n++ {
		err := try()
		var r *Refused
		if n >= 3 || !errors.As(err, &r) || r.Code != http.StatusTooManyRequests {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(r.After+1) * time.Second):
		}
	}
}

func (a *API) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return patient(ctx, func() error {
		// A connection can die without a word, for example while the laptop sleeps
		ctx, done := context.WithTimeout(ctx, 90*time.Second)
		defer done()
		return a.do(ctx, method, "application/json", bytes.NewReader(body), out)
	})
}

// say sends a text of any length, in several messages when it is too long for one
func (a *API) say(ctx context.Context, chat int64, text string) error {
	return a.write(ctx, chat, text, false)
}

// quiet: the phone shows it, but makes no sound
func (a *API) write(ctx context.Context, chat int64, text string, quiet bool) error {
	for _, part := range split(text, 4096) {
		params := map[string]any{"chat_id": chat, "text": part, "disable_notification": quiet, "link_preview_options": map[string]any{"is_disabled": true}}
		if err := a.call(ctx, "sendMessage", params, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *API) react(ctx context.Context, chat int64, message int64, emoji string) error {
	return a.call(ctx, "setMessageReaction", map[string]any{
		"chat_id": chat, "message_id": message, "reaction": []map[string]string{{"type": "emoji", "emoji": emoji}},
	}, nil)
}

// send sends one file. A picture that Telegram doesn't want to show as a photo goes as a file.
func (a *API) send(ctx context.Context, chat int64, path, caption string, original bool) error {
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a file", path)
	case info.Size() == 0:
		return fmt.Errorf("%s is empty", path)
	case info.Size() > mostSent:
		return fmt.Errorf("%s has %d MB, bots can only send 50 MB", path, info.Size()>>20)
	}
	method, field := "sendDocument", "document"
	if !original {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".jpg", ".jpeg", ".png", ".webp":
			if info.Size() <= mostPhoto {
				method, field = "sendPhoto", "photo"
			}
		case ".mp4", ".mov", ".m4v":
			method, field = "sendVideo", "video"
		case ".gif":
			method, field = "sendAnimation", "animation"
		}
	}
	err = patient(ctx, func() error { return a.upload(ctx, method, field, chat, path, caption) })
	if method == "sendPhoto" && refusedWith(err, http.StatusBadRequest) {
		err = patient(ctx, func() error { return a.upload(ctx, "sendDocument", "document", chat, path, caption) })
	}
	return err
}

func (a *API) upload(ctx context.Context, method, field string, chat int64, path, caption string) error {
	ctx, done := context.WithTimeout(ctx, 20*time.Minute)
	defer done()
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	read, write := io.Pipe()
	defer read.Close()
	form := multipart.NewWriter(write)
	go func() {
		write.CloseWithError(func() error {
			fields := [][2]string{{"chat_id", strconv.FormatInt(chat, 10)}, {"caption", caption}}
			if method == "sendVideo" {
				fields = append(fields, [2]string{"supports_streaming", "true"})
			}
			for _, one := range fields {
				if one[1] == "" {
					continue
				}
				if err := form.WriteField(one[0], one[1]); err != nil {
					return err
				}
			}
			part, err := form.CreateFormFile(field, filepath.Base(path))
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, f); err != nil {
				return err
			}
			return form.Close()
		}())
	}()
	return a.do(ctx, method, form.FormDataContentType(), read, nil)
}

// fetch loads a file the user has sent and writes it to `to`, which must not exist yet
func (a *API) fetch(ctx context.Context, id, to string) (int64, error) {
	ctx, done := context.WithTimeout(ctx, 5*time.Minute)
	defer done()
	var file struct {
		Path string `json:"file_path"`
	}
	if err := a.call(ctx, "getFile", map[string]any{"file_id": id}, &file); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/file/bot"+a.token+"/"+file.Path, nil)
	if err != nil {
		return 0, a.clean(err)
	}
	res, err := a.http.Do(req)
	if err != nil {
		return 0, a.clean(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("the file didn't come (%d)", res.StatusCode)
	}
	// Under another name until it is complete
	part := to + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	size, err := io.Copy(f, io.LimitReader(res.Body, mostFetched+1))
	err = errors.Join(err, f.Close())
	if err == nil && size > mostFetched {
		err = errors.New("the file is larger than Telegram allows")
	}
	if err == nil {
		err = os.Rename(part, to)
	}
	if err != nil {
		os.Remove(part)
		return 0, a.clean(err)
	}
	return size, nil
}

// split cuts a text into parts that Telegram takes, at the end of a line where that is possible.
// Telegram counts like UTF-16, most emojis are two there.
func split(text string, most int) []string {
	var out []string
	text = strings.TrimSpace(text)
	for text != "" {
		count, line, end := 0, 0, len(text)
		for i, r := range text {
			wide := 1
			if r > 0xffff {
				wide = 2
			}
			if count+wide > most {
				end = i
				break
			}
			count += wide
			if r == '\n' {
				line = i
			}
		}
		if end < len(text) && line > end/2 {
			end = line
		}
		if part := strings.TrimSpace(text[:end]); part != "" {
			out = append(out, part)
		}
		text = strings.TrimSpace(text[end:])
	}
	return out
}
