package pi

// script is the whole of the shell program that starts pi, and it is a constant: no model name, address, key or task
// text is ever in it. Everything that varies reaches it as an argument (pi's flags, after the script's own name) or as
// an environment variable (the two files' text). It writes models.json and settings.json into a folder of its own in
// the sandbox's writable home, so pi finds no configuration but ours, then replaces itself with pi: the sandbox kills
// pi directly at a cap, and no shell is left holding the stdin or the output. The trap does not run after exec; the
// folder goes with the container.
const script = `set -eu
dir=$(mktemp -d "${HOME:-/tmp}/pi.XXXXXX")
trap 'rm -rf "$dir"' EXIT
umask 077
printf '%s' "$YGG_PI_MODELS" > "$dir/models.json"
printf '%s' "$YGG_PI_SETTINGS" > "$dir/settings.json"
PI_CODING_AGENT_DIR="$dir" PI_OFFLINE=1 exec pi "$@"
`

// scriptName is the name the script gives itself ($0): the arguments after it are pi's.
const scriptName = "pi-session"

// The names of the variables that carry the two files' text into the script.
const (
	modelsVar   = "YGG_PI_MODELS"
	settingsVar = "YGG_PI_SETTINGS"
)
