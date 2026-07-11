package logo

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/admAgent/admAgent/internal/i18n"
	"github.com/admAgent/admAgent/internal/ui/styles"
)

type Opts struct {
	BrandColorA color.Color
	BrandColorB color.Color
	TextColor   color.Color
	Width       int
}

func cleanVersion(v string) string {
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i]
	}
	return v
}

func Render(base lipgloss.Style, version string, o Opts) string {
	lines := []string{
		i18n.S("ADM-Agent is specifically developed for local large model adaptation"),
		i18n.S("Please use with ADM one-click local model deployment tool for better results"),
		i18n.S("Our mission is to make large models affordable for everyone"),
		fmt.Sprintf(i18n.S("Current version: %s"), cleanVersion(version)),
	}

	var sb strings.Builder
	for i, line := range lines {
		var styledLine string
		if i == 0 {
			agentPart := "ADM-Agent"
			restPart := i18n.S(" is specifically developed for local large model adaptation")
			gradAgent := styles.ApplyBoldForegroundGrad(base, agentPart, o.BrandColorA, o.BrandColorB)
			restStyled := base.Foreground(o.TextColor).Render(restPart)
			styledLine = gradAgent + restStyled
		} else {
			styledLine = base.Foreground(o.TextColor).Render(line)
		}

		lineWidth := lipgloss.Width(styledLine)
		pad := (o.Width - lineWidth) / 2
		if pad < 0 {
			pad = 0
		}
		sb.WriteString(strings.Repeat(" ", pad))
		sb.WriteString(styledLine)
		if i < len(lines)-1 {
			sb.WriteString("\n")
		}
	}

	return sb.String()
}

func SmallRender(t *styles.Styles, version string) string {
	text := fmt.Sprintf("ADM-Agent %s", cleanVersion(version))
	return styles.ApplyBoldForegroundGrad(t.Logo.GradCanvas, text,
		t.Logo.SmallGradFromColor, t.Logo.SmallGradToColor)
}

func DefaultOpts(width int) Opts {
	return Opts{
		Width:       width,
		BrandColorA: color.RGBA{R: 255, G: 0, B: 255, A: 255},
		BrandColorB: color.RGBA{R: 0, G: 100, B: 255, A: 255},
		TextColor:   color.RGBA{R: 180, G: 180, B: 180, A: 255},
	}
}
