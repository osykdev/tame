package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/text/unicode/norm"
)

type theme struct {
	highlightBg   lipgloss.AdaptiveColor
	title         lipgloss.Style
	meta          lipgloss.Style
	activeBorder  lipgloss.Style
	dimBorder     lipgloss.Style
	paneTitle     lipgloss.Style
	paneTitleDim  lipgloss.Style
	cursorRow     lipgloss.Style
	folderRow     lipgloss.Style
	stagedCheck   lipgloss.Style
	unstagedCheck lipgloss.Style
	editedBadge   lipgloss.Style
	conflictBadge lipgloss.Style
	renameOld     lipgloss.Style
	renameArrow   lipgloss.Style
	renameNew     lipgloss.Style
	renameBadge   lipgloss.Style
	renameMarker  lipgloss.Style
	noopText      lipgloss.Style
	dimText       lipgloss.Style
	statusOK      lipgloss.Style
	statusErr     lipgloss.Style
	statusWarn    lipgloss.Style
	helpBar       lipgloss.Style
	inputBox      lipgloss.Style
	tabActive     lipgloss.Style
	tabInactive   lipgloss.Style
}

func defaultTheme() theme {
	accent := lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#60A5FA"}
	muted := lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	borderDim := lipgloss.AdaptiveColor{Light: "#D1D5DB", Dark: "#374151"}
	green := lipgloss.AdaptiveColor{Light: "#059669", Dark: "#34D399"}
	amber := lipgloss.AdaptiveColor{Light: "#D97706", Dark: "#FBBF24"}
	cyan := lipgloss.AdaptiveColor{Light: "#0284C7", Dark: "#38BDF8"}
	red := lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}
	highlightBg := lipgloss.AdaptiveColor{Light: "#EFF6FF", Dark: "#1E293B"}

	return theme{
		highlightBg:   highlightBg,
		title:         lipgloss.NewStyle().Bold(true).Foreground(accent),
		meta:          lipgloss.NewStyle().Foreground(muted),
		activeBorder:  lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(0, 1),
		dimBorder:     lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(borderDim).Padding(0, 1),
		paneTitle:     lipgloss.NewStyle().Bold(true).Foreground(accent),
		paneTitleDim:  lipgloss.NewStyle().Bold(true).Foreground(muted),
		cursorRow:     lipgloss.NewStyle().Background(highlightBg).Bold(true),
		folderRow:     lipgloss.NewStyle().Bold(true),
		stagedCheck:   lipgloss.NewStyle().Foreground(green).Bold(true),
		unstagedCheck: lipgloss.NewStyle().Foreground(muted),
		editedBadge:   lipgloss.NewStyle().Foreground(amber),
		conflictBadge: lipgloss.NewStyle().Foreground(red).Bold(true),
		renameOld:     lipgloss.NewStyle().Foreground(muted),
		renameArrow:   lipgloss.NewStyle().Foreground(amber).Bold(true),
		renameNew:     lipgloss.NewStyle().Foreground(cyan).Bold(true),
		renameBadge:   lipgloss.NewStyle().Foreground(cyan).Bold(true),
		renameMarker:  lipgloss.NewStyle().Foreground(amber).Bold(true),
		noopText:      lipgloss.NewStyle().Foreground(muted),
		dimText:       lipgloss.NewStyle().Foreground(muted),
		statusOK:      lipgloss.NewStyle().Foreground(green).Bold(true),
		statusErr:     lipgloss.NewStyle().Foreground(red).Bold(true),
		statusWarn:    lipgloss.NewStyle().Foreground(amber),
		helpBar:       lipgloss.NewStyle().Foreground(muted),
		inputBox:      lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(0, 1),
		tabActive:     lipgloss.NewStyle().Bold(true).Foreground(accent).Underline(true),
		tabInactive:   lipgloss.NewStyle().Foreground(muted),
	}
}

func formatBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func displayNFC(s string) string {
	return norm.NFC.String(s)
}

func displayShortPath(p string) string {
	nfc := displayNFC(p)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeNFC := displayNFC(filepath.Clean(home))
		if nfc == homeNFC {
			return "~"
		}
		if strings.HasPrefix(nfc, homeNFC+string(filepath.Separator)) {
			return "~" + strings.TrimPrefix(nfc, homeNFC)
		}
	}
	return nfc
}

func formatNumber(n int) string {
	if n < 0 {
		return "-" + formatNumber(-n)
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var out strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		out.WriteString(s[:rem])
		if len(s) > rem {
			out.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			out.WriteByte(',')
		}
		out.WriteString(s[i : i+3])
	}
	return out.String()
}

func truncateStr(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	nfc := norm.NFC.String(s)
	if lipgloss.Width(nfc) <= maxCols {
		return nfc
	}
	if maxCols == 1 {
		return "…"
	}
	return ansi.Truncate(nfc, maxCols, "…")
}
