# Claude Code in your Telegram

A small program that connects one Claude Code chat with your own Telegram bot:

- Everything Claude does arrives in Telegram: every step without a sound, your messages from the terminal and the final answers with one.
- What you write to the bot, Claude reads and answers. Photos and files work in both directions.
- Only the people you allow are heard. No port is opened on your computer.
- Sending the steps costs no tokens: the program reads the record Claude Code writes anyway.

Made and tried on Linux. It needs [Go](https://go.dev/dl/) 1.27 or newer, and git. No other packages.

## Add it to a project

Run this in the main folder of the project:

```bash
git clone https://github.com/keesouwoudba/telegram-claude-code-connector-logger.git telegram
echo "telegram/" >> .gitignore
cd telegram
go build -o bot .
```

Then:

1. Make a **new bot for every project**: in Telegram, write to **@BotFather**, send `/newbot`, name it after the project and copy the token. Write to **@userinfobot** to see your own number.
2. Make a file `.env` in the `telegram` folder (or in the main folder of the project):

   ```
   TELEGRAM_BOT_TOKEN=the token from BotFather
   ALLOWED_USERS=your number
   ```

   Several people: `ALLOWED_USERS=111,222`. The steps go to the first one.
3. Open your bot in Telegram and press **Start**. Before that it may not write to you.
4. Start it: `./bot`
5. Run `./logger.sh setup` and put what it shows into `.claude/settings.local.json` of the project. If the file already has other settings, only add the `hooks` part. If nothing arrives after that, restart Claude Code once.

Or tell Claude in that project: "Read telegram/AGENTS.md and set it up."

## Use it

| Command | What it does |
|---|---|
| `./bot` | starts it in the background |
| `./bot status` | is it running? |
| `./bot stop` | ends it |
| `./bot say "text"` | writes to you, with a sound |
| `./bot send -m "text" a.jpg b.mp4` | sends files. `-f` keeps the full quality |
| `./bot wait` | waits for your next messages, prints them and ends. Claude uses this |
| `./logger.sh setup` | shows the hooks for a project |

Writing `stop` in Telegram pauses everything it sends, `/start` goes on. What happened in between isn't sent later. After restarting the computer, start it again with `./bot`.

Two signs show you at once what a message is:

- 🚨🚨🚨 Claude needs you: a command to run, an approval, or a question it can't go on without. The bot adds the signs by itself when a text contains the sentence `My questions to you are (?)`, in small or capital letters. Under it stands what Claude needs.
- ❄️❄️❄️❄️❄️❄️ at the top and the bottom: the answer to something you asked here. The sentence for this one is `My reply to you is (!)`.

## Get a new version

```bash
cd telegram
./bot stop
git pull
go build -o bot .
./bot
```

## A repository inside a repository

Git always works with the nearest `.git` folder, going upwards.

- In a **new empty** folder inside a project there is no own `.git` yet. `git pull` there would pull the **project**, not this program. That's why the first time is `git clone`.
- After cloning, `telegram` has its own `.git`. `git pull`, `git commit` and so on inside of it only touch this program, never the project around it.
- The project would see `telegram` as a foreign repository and only save a link to it, without the files. The line `telegram/` in the project's `.gitignore` prevents that.

## One bot for each project

Telegram gives each message to only one running copy. If two projects share a token, your messages land in one or the other by chance. So:

- Every project gets its own bot and its own token, in its own `.env`. Then each project is also its own chat in Telegram.
- Delete bots you don't use any more. A forgotten token is a key that still works. In **@BotFather**: `/mybots` shows all your bots, `/deletebot` removes one for good.
- If a token was ever seen by somebody else, or stood in a chat or in git: `/revoke` in @BotFather makes a new one and the old one stops working. Put the new one into `.env` and start the bot again.

## Good to know

- One copy follows one chat at a time. With two Claude chats in the same project some steps can be skipped.
- `.env`, your messages, received files and the log stay on your computer, see `.gitignore`. The bot refuses to send files that look like passwords or keys.
- What Claude writes goes through Telegram's servers. Don't use it for work that may not leave your computer.

## Files

| File | What is in it |
|---|---|
| `main.go` | the commands, the settings, starting and stopping |
| `api.go` | talking to Telegram |
| `inbox.go` | receiving your messages and files |
| `steps.go` | the logger: reads the record of the chat and sends what is new |
| `logger.sh` | connects the logger with Claude Code |
| `bot_test.go` | tests with a pretended Telegram: `go test ./...` |
| `AGENTS.md` | how Claude should set it up and use it |
