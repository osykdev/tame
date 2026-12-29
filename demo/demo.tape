# Record with: vhs demo/demo.tape
Output demo/tame-demo.gif

Set Shell "zsh"
Set FontSize 15
Set Width 1200
Set Height 680
Set Padding 20
Set Theme "Catppuccin Mocha"

Hide
Type "bash demo/setup-demo.sh ./demo-downloads && clear"
Enter
Sleep 500ms
Show

Type "tame"
Enter
Sleep 1800ms

# Select "2. Choose a folder…" or run directly on ./demo-downloads
Type "q"
Sleep 400ms
Type "tame ./demo-downloads"
Enter
Sleep 1500ms

# Confirm pre-flight token estimate
Enter
Sleep 2500ms

# Flip across the 3 distinct strategies with Right / Left arrows
Right
Sleep 1400ms
Right
Sleep 1400ms
Left
Sleep 1000ms

# Navigate Before list & edit one destination inline
Down
Sleep 400ms
Type "e"
Sleep 400ms
Ctrl+U
Type "01_finance/2026"
Sleep 700ms
Enter
Sleep 900ms

# Apply staged moves
Enter
Sleep 1800ms
Enter
Sleep 500ms

# Demonstrate instant transactional undo
Type "tame undo"
Enter
Sleep 1800ms
