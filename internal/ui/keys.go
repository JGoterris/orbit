package ui

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
)

func csiDir(dir byte, mod int) []byte {
	if mod <= 1 {
		return []byte{'\x1b', '[', dir}
	}
	return []byte(fmt.Sprintf("\x1b[1;%d%c", mod, dir))
}

// keyBytes translates a key press into what a terminal program expects on its stdin.
func keyBytes(k tea.KeyMsg) []byte {
	prefix := func(b []byte) []byte {
		if k.Alt {
			return append([]byte{0x1b}, b...)
		}
		return b
	}
	altMod := func(base int) int {
		if k.Alt {
			return base + 2
		}
		return base
	}
	switch k.Type {
	case tea.KeyRunes:
		return prefix([]byte(string(k.Runes)))
	case tea.KeySpace:
		return prefix([]byte{' '})
	case tea.KeyEnter:
		return prefix([]byte{'\r'})
	case tea.KeyTab:
		return prefix([]byte{'\t'})
	case tea.KeyShiftTab:
		return []byte("\x1b[Z")
	case tea.KeyBackspace:
		return prefix([]byte{0x7f})
	case tea.KeyDelete:
		if k.Alt {
			return []byte("\x1b[3;3~")
		}
		return []byte("\x1b[3~")
	case tea.KeyEsc:
		return []byte{0x1b}
	case tea.KeyUp:
		return csiDir('A', altMod(1))
	case tea.KeyDown:
		return csiDir('B', altMod(1))
	case tea.KeyRight:
		return csiDir('C', altMod(1))
	case tea.KeyLeft:
		return csiDir('D', altMod(1))
	case tea.KeyHome:
		return csiDir('H', altMod(1))
	case tea.KeyEnd:
		return csiDir('F', altMod(1))
	case tea.KeyShiftUp:
		return csiDir('A', altMod(2))
	case tea.KeyShiftDown:
		return csiDir('B', altMod(2))
	case tea.KeyShiftRight:
		return csiDir('C', altMod(2))
	case tea.KeyShiftLeft:
		return csiDir('D', altMod(2))
	case tea.KeyShiftHome:
		return csiDir('H', altMod(2))
	case tea.KeyShiftEnd:
		return csiDir('F', altMod(2))
	case tea.KeyCtrlUp:
		return csiDir('A', altMod(5))
	case tea.KeyCtrlDown:
		return csiDir('B', altMod(5))
	case tea.KeyCtrlRight:
		return csiDir('C', altMod(5))
	case tea.KeyCtrlLeft:
		return csiDir('D', altMod(5))
	case tea.KeyCtrlHome:
		return csiDir('H', altMod(5))
	case tea.KeyCtrlEnd:
		return csiDir('F', altMod(5))
	case tea.KeyCtrlShiftUp:
		return csiDir('A', altMod(6))
	case tea.KeyCtrlShiftDown:
		return csiDir('B', altMod(6))
	case tea.KeyCtrlShiftRight:
		return csiDir('C', altMod(6))
	case tea.KeyCtrlShiftLeft:
		return csiDir('D', altMod(6))
	case tea.KeyCtrlShiftHome:
		return csiDir('H', altMod(6))
	case tea.KeyCtrlShiftEnd:
		return csiDir('F', altMod(6))
	case tea.KeyPgUp:
		return []byte("\x1b[5~")
	case tea.KeyPgDown:
		return []byte("\x1b[6~")
	case tea.KeyCtrlPgUp:
		return []byte("\x1b[5;5~")
	case tea.KeyCtrlPgDown:
		return []byte("\x1b[6;5~")
	case tea.KeyInsert:
		return []byte("\x1b[2~")
	case tea.KeyF1:
		return []byte("\x1bOP")
	case tea.KeyF2:
		return []byte("\x1bOQ")
	case tea.KeyF3:
		return []byte("\x1bOR")
	case tea.KeyF4:
		return []byte("\x1bOS")
	case tea.KeyF5:
		return []byte("\x1b[15~")
	case tea.KeyF6:
		return []byte("\x1b[17~")
	case tea.KeyF7:
		return []byte("\x1b[18~")
	case tea.KeyF8:
		return []byte("\x1b[19~")
	case tea.KeyF9:
		return []byte("\x1b[20~")
	case tea.KeyF10:
		return []byte("\x1b[21~")
	case tea.KeyF11:
		return []byte("\x1b[23~")
	case tea.KeyF12:
		return []byte("\x1b[24~")
	}
	// ctrl+letter and the other control keys are their own byte values
	if k.Type >= 0 && k.Type < 32 || k.Type == 127 {
		return prefix([]byte{byte(k.Type)})
	}
	return nil
}
