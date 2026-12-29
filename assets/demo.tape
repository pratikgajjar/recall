# Records recall searching a synthetic pi, Claude Code, and Codex history.
# Run from the repo root with vhs assets/demo.tape.
# Requires VHS 2.0.1, ttyd, ffmpeg, JetBrains Mono, Go, Git with release tags, and Python 3.

Output "assets/demo.gif"
Output "assets/demo.mp4"

Set Shell "bash"
Set Columns 140
Set Rows 38
Set FontFamily "JetBrains Mono"
Set FontSize 15
Set Theme "GitHub Dark"
Set Padding 14
Set Framerate 20
Set TypingSpeed 28ms
Set WaitTimeout 60s

Hide
Type "assets/demo-launch.sh"
Enter
Wait+Screen /~ \$/
Show
Sleep 400ms

Type "recall plugin install claude"
Enter
Sleep 1200ms

Type "recall index"
Enter
Sleep 1600ms

Type "recall doctor"
Enter
Sleep 2100ms

Type 'recall find "flaky checkout test" --limit 3'
Enter
Sleep 4800ms

Type "recall show pi:d55c7672-c4c7-5f18-9158-6150809d66b4 --role user,assistant"
Enter
Sleep 6s

Hide
Ctrl+D
Sleep 400ms
