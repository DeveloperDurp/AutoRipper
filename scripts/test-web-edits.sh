#!/usr/bin/env bash
# Run against an idle local AutoRipper with playwright-cli and Chromium installed.
# Usage: bash scripts/test-web-edits.sh [port]
set -euo pipefail

browser() { playwright-cli -s="edits-$$" "$@" --raw; }
browser open --browser=chromium
trap 'browser close' EXIT
browser route '**/api/lookup' --status=409 --body='{"error":"Lookup conflict"}'
browser goto "http://127.0.0.1:${1:-8080}"
browser eval 'updateState({phase:"ready",scan:{
  scanId:"fixture", queryTitle:"Coast", season:1,
  seasonEpisodes:[{season:"1",episode:"1-2",title:"Tide",exists:true}],
  suggestions:[{title:{number:1},kind:"Episode",media:"Coast",season:"1",
    episode:"01-02",episodeTitle:"Tide",exists:true},
    {title:{number:2},kind:"Episode",media:"Coast",season:"1",
    episode:"3",episodeTitle:"Break",selected:true,exists:false}]
}})'

failed=0
expect() {
  echo "$1: $2"
  # Match glob patterns such as '*S01E01-02*'.
  # shellcheck disable=SC2053
  if [[ $2 != $3 ]]; then
    echo "Expected $3" >&2
    failed=1
  fi
}
expect "Range in picker" "$(browser eval 'seqStartEp.options[0].textContent')" '*S01E01-02*'
badge='document.querySelector("#item-1 .badge.exists")?.checkVisibility() ?? false'
expect "Confirmed" "$(browser eval "$badge")" true
browser fill '#episode-1' 3
expect "Edited" "$(browser eval "$badge")" false
browser click '#showHidden'
expect "After redraw" "$(browser eval "$badge")" false
browser fill '#episode-1' 1-2
expect "Restored" "$(browser eval "$badge")" true

badge='document.querySelector("#item-2 .badge.exists")?.checkVisibility() ?? false'
expect "No original file" "$(browser eval "$badge")" false
browser select '#seqStartEp' 0
browser click '#seqBar button'
expect "Assigned from catalog" "$(browser eval "$badge")" true
browser fill '#episode-2' 4
expect "Edited assignment" "$(browser eval "$badge")" false
browser fill '#episode-2' 01-02
expect "Restored assignment" "$(browser eval "$badge")" true

# Submit twice in the same event loop turn, with a live state refresh between them.
pending=$(browser eval 'lookupBar.requestSubmit(), updateState(appState), lookupBar.requestSubmit(), btnLookup.disabled')
expect "Disabled during refresh" "$pending" true
expect "Lookup requests" "$(browser requests | grep -c 'POST.*/api/lookup ')" 1
expect "Conflict shown" "$(browser eval 'alertBox.textContent')" '"Lookup conflict"'
expect "Ready to retry" "$(browser eval 'btnLookup.disabled')" false
expect "State rendered" "$(browser eval 'stateError.hidden')" true
exit "$failed"
