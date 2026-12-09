# vhs tape for the `make demo` recording (https://github.com/charmbracelet/vhs).
#   vhs docs/demo.tape          -> demo.gif in the repository root (not committed)
# Run it once without recording first (`make demo`) so the hub image is built
# and the Go build cache is warm; the recording then shows only the demo.
# DEMO_PACE pauses after each PASS line so a viewer can read it.
Output demo.gif

Set Shell "bash"
Set FontSize 14
Set Width 1600
Set Height 1000
Set TypingSpeed 40ms
Set Theme "Builtin Dark"

Type "DEMO_PACE=1500ms make demo"
Sleep 500ms
Enter
# About 1.5 minutes of demo plus the pauses; vhs stops at the end of the tape.
Sleep 130s
