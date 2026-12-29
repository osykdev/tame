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

Type "tame ./demo-downloads"
Enter
Sleep 1500ms

# Confirm pre-flight token estimate
Enter
Sleep 3000ms

# Navigate split-pane After tree and toggle one item
Down
Sleep 400ms
Space
Sleep 500ms
Down
Sleep 400ms

# Edit destination inline
Type "e"
Sleep 400ms
Ctrl+U
Type "finance/2026"
Sleep 600ms
Enter
Sleep 800ms

# Apply staged moves
Enter
Sleep 1800ms
Enter
Sleep 500ms

# Demonstrate instant transactional undo
Type "tame undo"
Enter
Sleep 1800ms
