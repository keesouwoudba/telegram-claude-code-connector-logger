#!/usr/bin/env bash
# Sends everything Claude Code does to your Telegram: each step without a sound, your messages and the final answers with one.
# It's only a program that reads Claude's own record of the chat, so it costs no tokens. The work itself is in steps.go.
#
#   ./logger.sh setup     shows what to put into a project, so its chats are sent too
#   ./logger.sh           this is what Claude Code calls by itself, with one event as JSON
#
# It sends as long as the bot runs (./bot starts it, ./bot stop ends it). Writing "stop" in Telegram pauses it, /start goes on.
set -euo pipefail

here=$(dirname "$(realpath "$0")")

if [ ! -x "$here/bot" ]; then
	echo "The program is missing. Build it once: cd $here && go build -o bot ." >&2
	exit 1
fi

case "${1:-}" in
"")
	exec "$here/bot" mirror
	;;
setup)
	hook='[{ "hooks": [{ "type": "command", "command": "'$here'/logger.sh", "args": [], "timeout": 60, "async": true }] }]'
	echo "Put this into .claude/settings.local.json of the project. If the file has other settings, only add the \"hooks\" part:" >&2
	echo >&2
	cat <<-END
		{
		  "hooks": {
		    "UserPromptSubmit": $hook,
		    "PreToolUse": $hook,
		    "Stop": $hook
		  }
		}
	END
	;;
*)
	echo "Use: logger.sh setup" >&2
	exit 1
	;;
esac
