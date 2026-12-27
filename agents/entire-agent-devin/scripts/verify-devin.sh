#!/usr/bin/env bash
# Capture real Devin CLI hook payloads and sessions.db rows.
#
# Works in throwaway git repos under a probe directory; it never edits an
# existing Devin config. Sessions it creates stay in Devin's own store (remove
# them with `devin rm <id>`). Requires `devin auth login` and python3.
#
# Usage: verify-devin.sh [--probe-dir DIR] [--patch-model MODEL] [--timeout SECS]
set -euo pipefail

PROBE_DIR="${TMPDIR:-/tmp}/probe-devin-$(date +%s)"
PATCH_MODEL="" # a GPT-family model, to exercise the apply_patch tool
LIMIT=90       # seconds allowed per devin run
while [[ $# -gt 0 ]]; do
  case "$1" in
    --probe-dir) PROBE_DIR="$2"; shift 2 ;;
    --patch-model) PATCH_MODEL="$2"; shift 2 ;;
    --timeout) LIMIT="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

command -v devin >/dev/null || { echo "FAIL: devin not in PATH" >&2; exit 1; }
if devin auth status 2>&1 | grep -qi "not logged in"; then
  echo "FAIL: run 'devin auth login' first" >&2; exit 1
fi
mkdir -p "$PROBE_DIR"
PROBE_DIR="$(cd "$PROBE_DIR" && pwd)"
echo "devin:  $(devin --version)"
echo "probe:  $PROBE_DIR"

cat >"$PROBE_DIR/dump.py" <<'PY'
"""Hook: save stdin, Devin/Claude env vars and, at Stop/SessionEnd, the session's rows."""
import json, os, pathlib, sqlite3, sys, time

out, origin = pathlib.Path(sys.argv[1]), sys.argv[2]
raw = sys.stdin.read()
try:
    payload = json.loads(raw)
except ValueError:
    payload = {"unparsed": raw}
event, sid = payload.get("hook_event_name", "unknown"), payload.get("session_id", "")
data = pathlib.Path(os.environ.get("XDG_DATA_HOME") or pathlib.Path.home() / ".local/share") / "devin"
transcript = data / "cli/transcripts" / f"{sid}.json"
record = {
    "origin": origin,
    "payload": payload,
    "env": {k: v for k, v in os.environ.items() if k in (
        "DEVIN_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "DEVIN_SESSION_STORE")},
    "transcript_exists": transcript.exists(),
    "transcript_mtime": transcript.stat().st_mtime if transcript.exists() else None,
}
stem = out / f"{time.time_ns()}-{origin}-{event}"
stem.with_suffix(".json").write_text(json.dumps(record, indent=2))
if origin == "devin" and event in ("Stop", "SessionEnd"):
    db = sqlite3.connect(f"file:{data / 'cli/sessions.db'}?mode=ro", uri=True, timeout=2)
    db.row_factory = sqlite3.Row
    rows = {}
    for table, key in (("sessions", "id"), ("message_nodes", "session_id"),
                       ("tool_call_state", "session_id"), ("subagent_heads", "session_id")):
        rows[table] = [dict(r) for r in db.execute(f"SELECT * FROM {table} WHERE {key} = ?", (sid,))]
    stem.with_suffix(".db.json").write_text(json.dumps(rows, indent=2))
PY

# make_repo NAME: git repo whose hooks dump into $PROBE_DIR/NAME/captures. The
# .claude hooks show whether Devin also fires hooks installed for Claude Code.
make_repo() {
  local root="$PROBE_DIR/$1"
  mkdir -p "$root/repo/.devin" "$root/repo/.claude" "$root/captures"
  git -C "$root/repo" init -q
  printf 'alpha\n' >"$root/repo/a.txt"
  python3 -I - "$root" "$PROBE_DIR/dump.py" <<'PY'
import json, pathlib, shlex, sys
root, dump = pathlib.Path(sys.argv[1]), sys.argv[2]
events = ["SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop",
          "PreCompact", "PostCompact", "PostCompaction", "SessionTitle", "SessionEnd"]
def hooks(origin, names):
    cmd = shlex.join(["python3", "-I", dump, str(root / "captures"), origin])
    return {n: [{"matcher": "", "hooks": [{"type": "command", "command": cmd}]}] for n in names}
(root / "repo/.devin/hooks.v1.json").write_text(json.dumps(hooks("devin", events), indent=2))
(root / "repo/.claude/settings.json").write_text(
    json.dumps({"hooks": hooks("claude", ["SessionStart", "Stop"])}, indent=2))
PY
}

# run_devin NAME LOG ARGS...: one print-mode run, killed after $LIMIT seconds.
run_devin() {
  local root="$PROBE_DIR/$1" log="$PROBE_DIR/$1/$2"; shift 2
  (cd "$root/repo" && exec perl -e 'alarm shift; exec @ARGV' "$LIMIT" \
    devin --process-model in-process --permission-mode dangerous \
    --respect-workspace-trust false "$@") >"$log" 2>&1 </dev/null ||
    echo "WARN: $log exited non-zero"
}

last_session() {
  python3 -I - "$PROBE_DIR/$1/captures" <<'PY'
import json, pathlib, sys
for p in sorted(pathlib.Path(sys.argv[1]).glob("*-devin-Stop.json")):
    sid = json.loads(p.read_text())["payload"].get("session_id", "")
print(sid if "sid" in dir() else "")
PY
}

scenario_resume() {
  make_repo resume
  run_devin resume new.log -p "Create hello.txt containing PROBE-ONE, then run 'cat hello.txt' in the shell. Reply PROBE-DONE-ONE."
  local sid; sid="$(last_session resume)"
  [[ -n "$sid" ]] || { echo "WARN: no Stop captured, skipping resume"; return 0; }
  run_devin resume resumed.log -r "$sid" -p "Edit a.txt so it says PROBE-TWO. Reply PROBE-DONE-TWO."
}

scenario_patch() {
  make_repo patch
  run_devin patch new.log --model "$PATCH_MODEL" -p "Use your patch tool to change alpha to PROBE-PATCH in a.txt. Reply PROBE-DONE-PATCH."
}

# Independent sessions in separate repos, so they can run side by side.
scenario_resume & pids=($!)
if [[ -n "$PATCH_MODEL" ]]; then scenario_patch & pids+=($!); fi
trap 'kill "${pids[@]}" 2>/dev/null || true' INT TERM
for pid in "${pids[@]}"; do wait "$pid" || echo "WARN: scenario failed"; done

python3 -I - "$PROBE_DIR" <<'PY'
import collections, json, pathlib, sys
probe, ok = pathlib.Path(sys.argv[1]), True
for root in sorted(p.parent for p in probe.glob("*/captures")):
    seen = collections.Counter()
    print(f"\n== {root.name}")
    for p in sorted((root / "captures").glob("*.json")):
        if p.name.endswith(".db.json"):
            continue
        r = json.loads(p.read_text())
        event = r["payload"].get("hook_event_name", "unknown")
        seen[(r["origin"], event)] += 1
        print(f"  {r['origin']:6} {event:17} transcript={r['transcript_exists']!s:5} env={sorted(r['env'])} keys={sorted(r['payload'])}")
    for event in ("SessionStart", "UserPromptSubmit", "Stop", "SessionEnd"):
        n = seen[("devin", event)]
        ok &= n > 0
        print(f"  {'PASS' if n else 'FAIL'} {event} x{n}")
sys.exit(0 if ok else 1)
PY
