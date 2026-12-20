package dispatch

import "strings"

// ANSI colors for the lights row.
const (
	ansiReset  = "\x1b[0m"
	ansiGrey   = "\x1b[90m"
	ansiYellow = "\x1b[33;1m"
	ansiBlink  = "\x1b[5m"
	ansiGreen  = "\x1b[32m"
	ansiRed    = "\x1b[31;1m"
	ansiAmber  = "\x1b[38;5;214m"
)

// Glyph returns the dot for a state: ● for anything lit, ○ for off.
func Glyph(state string) string {
	if state == Off || state == "" {
		return "○"
	}
	return "●"
}

// RenderLights renders the row left → right. color=false emits plain
// glyphs with a one-letter state suffix for non-off/non-done lights so
// the output stays readable when piped (A=active, W=waiting, F=failed).
func RenderLights(l Lights, color bool) string {
	var b strings.Builder
	for i, n := range LightOrder {
		if i > 0 {
			b.WriteByte(' ')
		}
		st := l.Get(n)
		if !color {
			b.WriteString(Glyph(st))
			switch st {
			case Active:
				b.WriteByte('A')
			case Waiting:
				b.WriteByte('W')
			case Failed:
				b.WriteByte('F')
			}
			continue
		}
		switch st {
		case Done:
			b.WriteString(ansiGreen)
		case Active:
			b.WriteString(ansiYellow + ansiBlink)
		case Waiting:
			b.WriteString(ansiAmber)
		case Failed:
			b.WriteString(ansiRed)
		default:
			b.WriteString(ansiGrey)
		}
		b.WriteString(Glyph(st))
		b.WriteString(ansiReset)
	}
	return b.String()
}

// LightsHeader is a compact legend aligned with RenderLights(color=true):
// the first letter of each light.
func LightsHeader() string {
	parts := make([]string, len(LightOrder))
	for i, n := range LightOrder {
		parts[i] = n[:1]
	}
	return strings.Join(parts, " ")
}
