package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type logoTickMsg struct {
	id int
}

const logoTickInterval = 110 * time.Millisecond

var tameLogoLines = []string{
	`  ______                     `,
	` /_  __/___ _____ ___  ___   `,
	`  / / / __ ` + "`" + `/ __ ` + "`" + `__ \/ _ \  `,
	` / / / /_/ / / / / / /  __/  `,
	`/_/  \__,_/_/ /_/ /_/\___/   `,
}

// Smooth cool-spectrum shimmer palette (Antigravity / modern terminal vibe).
var logoPaletteDark = []string{
	"#60A5FA", // sky blue
	"#38BDF8", // cyan
	"#2DD4BF", // teal
	"#34D399", // emerald
	"#4ADE80", // mint
	"#34D399", // emerald
	"#2DD4BF", // teal
	"#38BDF8", // cyan
	"#60A5FA", // sky blue
	"#818CF8", // soft indigo
}

var logoPaletteLight = []string{
	"#1D4ED8",
	"#0284C7",
	"#0D9488",
	"#059669",
	"#16A34A",
	"#059669",
	"#0D9488",
	"#0284C7",
	"#1D4ED8",
	"#4F46E5",
}

func logoTickCmd(id int) tea.Cmd {
	return tea.Tick(logoTickInterval, func(_ time.Time) tea.Msg {
		return logoTickMsg{id: id}
	})
}

// renderAnimatedLogo renders the 5-line tame ASCII art with a subtle diagonal color wave.
func renderAnimatedLogo(frame int) string {
	n := len(logoPaletteDark)
	var out []string
	for rowIdx, line := range tameLogoLines {
		var rb strings.Builder
		colIdx := 0
		for _, ch := range line {
			if ch == ' ' {
				rb.WriteRune(' ')
				colIdx++
				continue
			}
			// Diagonal wave moving left-to-right across columns and rows.
			wave := (colIdx/3 + rowIdx - frame) % n
			if wave < 0 {
				wave += n
			}
			color := lipgloss.AdaptiveColor{
				Light: logoPaletteLight[wave],
				Dark:  logoPaletteDark[wave],
			}
			rb.WriteString(lipgloss.NewStyle().Foreground(color).Bold(true).Render(string(ch)))
			colIdx++
		}
		out = append(out, rb.String())
	}
	return strings.Join(out, "\n")
}

func formatVersionBadge(version string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		return ""
	}
	if strings.EqualFold(v, "dev") {
		return "dev"
	}
	if !strings.HasPrefix(v, "v") {
		return "v" + v
	}
	return v
}

// renderLogoHeader joins the animated ASCII logo with right-side metadata lines (Mole style).
func renderLogoHeader(frame int, version string, subtitle string, metaLine string, statusLine string) string {
	logo := renderAnimatedLogo(frame)

	urlStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#60A5FA"})
	subStyle := lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#059669", Dark: "#86EFAC"})
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"})

	titleLine := urlStyle.Render("github.com/osykdev/tame")
	if badge := formatVersionBadge(version); badge != "" {
		titleLine += "  " + dimStyle.Render(badge)
	}

	rightLines := []string{
		"",
		titleLine,
		subStyle.Render(subtitle),
	}
	if metaLine != "" {
		rightLines = append(rightLines, dimStyle.Render(metaLine))
	}
	if statusLine != "" {
		rightLines = append(rightLines, statusLine)
	}

	rightBlock := strings.Join(rightLines, "\n")
	return lipgloss.NewStyle().MarginLeft(2).Render(
		lipgloss.JoinHorizontal(lipgloss.Top, logo, "  ", rightBlock),
	)
}
