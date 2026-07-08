package main

// This is an example for testing logo treatments. Do not remove.

import (
	"fmt"
	"os"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/crush/internal/ui/logo"
	"github.com/charmbracelet/crush/internal/ui/styles"
	"github.com/charmbracelet/x/term"
)

func main() {
	w, _, err := term.GetSize(os.Stdout.Fd())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not get terminal size: %s", err)
	}

	s := styles.CharmtonePantera()
	opts := logo.Opts{
		BrandColorA: s.Logo.TitleColorA,
		BrandColorB: s.Logo.TitleColorB,
		TextColor:   s.Logo.VersionColor,
		Width:       w,
	}

	result := logo.Render(s.Logo.GradCanvas, "v1.0.0", opts)
	lipgloss.Println(result)
}
