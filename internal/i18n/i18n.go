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

// Language identifies a supported UI language.
type Language string

const (
	// LangEN is English. It is the base/fallback language and always has a
	// translation available (the source string itself).
	LangEN Language = "en"
	// LangZH is Simplified Chinese.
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
		// LANGUAGE can carry a priority list ("zh_CN:en"); honour the order
		// instead of matching "en" anywhere in the raw string, which would
		// also mis-fire on locales like ben_BD or ven_ZA.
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

// localeLangCode extracts the primary language code from a locale entry,
// e.g. "zh_CN.UTF-8" -> "zh", "en-US" -> "en".
func localeLangCode(entry string) string {
	entry = strings.TrimSpace(entry)
	if i := strings.IndexAny(entry, "_-.@"); i >= 0 {
		entry = entry[:i]
	}
	return entry
}

// Set updates the active language and returns the value that was set. An empty
// string resets to English.
func Set(l Language) Language {
	if l == "" {
		l = LangEN
	}
	mu.Lock()
	current = l
	mu.Unlock()
	return l
}

// Get returns the active language.
func Get() Language {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// S translates the given English source text into the active language. Any
// additional arguments are formatted against the (possibly translated)
// template with fmt.Sprintf. When no arguments are supplied the source is
// returned verbatim, which also avoids fmt.Sprintf mis-handling literal "%"
// characters in unformatted strings.
func S(src string, args ...any) string {
	return translate(Get(), src, args...)
}

// T is like S but uses an explicit language instead of the active one.
func T(lang Language, src string, args ...any) string {
	return translate(lang, src, args...)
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
