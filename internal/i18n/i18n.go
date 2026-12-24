// Package i18n provides UI string localization for the tigerAgent TUI.
//
// The simplest way to use it is to wrap any user-facing English string at the
// call site:
//
//	label := i18n.S("New Session")
//
// The active language is a process-wide setting (the TUI is a single instance)
// controlled via Set/Get. When no translation exists for the active language
// the original English text is returned, so untranslated strings degrade
// gracefully instead of disappearing.
package i18n

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

type Language string

const (
	LangEN Language = "en"
	LangZH Language = "zh-CN"
)

var (
	mu      sync.RWMutex
	current Language = DetectDefault()
)

// DetectDefault returns the language implied by the process locale
// environment variables. When no locale is detected the default is
// Simplified Chinese, since tigerAgent primarily targets Chinese users.
func DetectDefault() Language {
	for _, e := range []string{
		os.Getenv("LC_ALL"),
		os.Getenv("LC_MESSAGES"),
		os.Getenv("LANG"),
		os.Getenv("LANGUAGE"),
	} {
		for _, entry := range strings.Split(strings.ToLower(e), ":") {
			switch localeLangCode(entry) {
			case "en", "english":
				return LangEN
			case "zh", "chinese":
				return LangZH
			}
		}
	}
	return LangZH
}

func localeLangCode(entry string) string {
	entry = strings.TrimSpace(entry)
	if i := strings.IndexAny(entry, "_-.@"); i >= 0 {
		entry = entry[:i]
	}
	return entry
}

func Set(l Language) Language {
	if l == "" {
		l = LangEN
	}
	mu.Lock()
	current = l
	mu.Unlock()
	return l
}

func Get() Language {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

func S(src string, args ...any) string {
	return translate(Get(), src, args...)
}

func translate(lang Language, src string, args ...any) string {
	if lang != LangEN {
		if table, ok := catalog[lang]; ok {
			if translated, ok := table[src]; ok {
				src = translated
			}
		}
	}
	if len(args) == 0 {
		return src
	}
	return fmt.Sprintf(src, args...)
}
