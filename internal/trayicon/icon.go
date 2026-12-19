package trayicon

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
)

const (
	iconSize         = 32
	icoHeaderSize    = 6
	icoDirEntrySize  = 16
	icoPayloadOffset = icoHeaderSize + icoDirEntrySize
)

// TrayLabels holds localized strings for the system tray menu and tooltip.
type TrayLabels struct {
	Status     string
	OpenWindow string
	SyncNow    string
	QuietMode  string
	Quit       string
	Tooltip    string
}

// RenderICO renders a crisp 32x32 Windows .ico container embedding a 32-bit RGBA PNG.
// When unreadCount > 0 and quietMode is false, a subtle badge dot is drawn in the top-right
// corner (#dc2626 red for VIP items, #f59e0b warm amber for normal unread items).
func RenderICO(unreadCount int, hasVIP bool, quietMode bool) []byte {
	img := renderIconImage(unreadCount, hasVIP, quietMode)

	var pngBuf bytes.Buffer
	// Encoding an in-memory 32x32 NRGBA image to bytes.Buffer cannot fail.
	_ = png.Encode(&pngBuf, img)
	pngBytes := pngBuf.Bytes()

	out := make([]byte, icoPayloadOffset+len(pngBytes))

	// ICONDIR (6 bytes)
	binary.LittleEndian.PutUint16(out[0:2], 0) // Reserved (must be 0)
	binary.LittleEndian.PutUint16(out[2:4], 1) // Type (1 = ICO)
	binary.LittleEndian.PutUint16(out[4:6], 1) // Image count (1)

	// ICONDIRENTRY (16 bytes)
	out[6] = iconSize // Width (32)
	out[7] = iconSize // Height (32)
	out[8] = 0        // Color palette count (0 = >= 8bpp)
	out[9] = 0        // Reserved
	binary.LittleEndian.PutUint16(out[10:12], 1)                     // Color planes
	binary.LittleEndian.PutUint16(out[12:14], 32)                    // Bits per pixel (32-bit RGBA)
	binary.LittleEndian.PutUint32(out[14:18], uint32(len(pngBytes))) // Image payload size
	binary.LittleEndian.PutUint32(out[18:22], icoPayloadOffset)      // Offset to PNG payload

	copy(out[icoPayloadOffset:], pngBytes)
	return out
}

// FormatTrayLabels produces localized tray menu items and hover tooltip for ja, en, and zh.
func FormatTrayLabels(lang string, replyCount, vipCount int, quiet bool) TrayLabels {
	if replyCount < 0 {
		replyCount = 0
	}
	if vipCount < 0 {
		vipCount = 0
	}

	switch normalizeLocale(lang) {
	case "zh":
		status := "全部清空"
		if replyCount > 0 {
			if vipCount > 0 {
				status = fmt.Sprintf("待回复 %d · VIP %d", replyCount, vipCount)
			} else {
				status = fmt.Sprintf("待回复 %d", replyCount)
			}
		}
		tooltip := "Mattermost Helper"
		if quiet {
			tooltip = "Mattermost Helper (静默模式)"
		} else if replyCount > 0 {
			tooltip = fmt.Sprintf("Mattermost Helper (待回复 %d)", replyCount)
		}
		return TrayLabels{
			Status:     status,
			OpenWindow: "打开主窗口",
			SyncNow:    "立即同步",
			QuietMode:  "静默模式",
			Quit:       "退出程序",
			Tooltip:    tooltip,
		}
	case "ja":
		status := "未処理なし"
		if replyCount > 0 {
			if vipCount > 0 {
				status = fmt.Sprintf("要返信 %d · VIP %d", replyCount, vipCount)
			} else {
				status = fmt.Sprintf("要返信 %d", replyCount)
			}
		}
		tooltip := "Mattermost Helper"
		if quiet {
			tooltip = "Mattermost Helper (サイレントモード)"
		} else if replyCount > 0 {
			tooltip = fmt.Sprintf("Mattermost Helper (要返信 %d)", replyCount)
		}
		return TrayLabels{
			Status:     status,
			OpenWindow: "ウィンドウを開く",
			SyncNow:    "今すぐ同期",
			QuietMode:  "サイレントモード",
			Quit:       "終了",
			Tooltip:    tooltip,
		}
	default:
		status := "All clear"
		if replyCount > 0 {
			if vipCount > 0 {
				status = fmt.Sprintf("Reply %d · VIP %d", replyCount, vipCount)
			} else {
				status = fmt.Sprintf("Reply %d", replyCount)
			}
		}
		tooltip := "Mattermost Helper"
		if quiet {
			tooltip = "Mattermost Helper (Quiet Mode)"
		} else if replyCount > 0 {
			tooltip = fmt.Sprintf("Mattermost Helper (Reply %d)", replyCount)
		}
		return TrayLabels{
			Status:     status,
			OpenWindow: "Open Window",
			SyncNow:    "Sync Now",
			QuietMode:  "Quiet Mode",
			Quit:       "Quit",
			Tooltip:    tooltip,
		}
	}
}

func normalizeLocale(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case lower == "zh" || strings.HasPrefix(lower, "zh-"):
		return "zh"
	case lower == "ja" || strings.HasPrefix(lower, "ja-"):
		return "ja"
	default:
		return "en"
	}
}

func renderIconImage(unreadCount int, hasVIP bool, quietMode bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, iconSize, iconSize))

	// Base tile: rounded square centered at (15.5, 15.5) with indigo #4f5bd5 fill.
	const (
		cx, cy     = 15.5, 15.5
		tileHalf   = 13.5
		tileRadius = 6.5

		// Inbox glyph inner rounded box + tray divider polyline.
		boxHalf    = 8.2
		boxRadius  = 2.8
		strokeHalf = 1.05
	)

	// Inbox divider polyline points (matches the brand Inbox mark in index.html).
	divider := [][2]float64{
		{7.3, 17.0},
		{11.7, 17.0},
		{13.3, 19.6},
		{17.7, 19.6},
		{19.3, 17.0},
		{23.7, 17.0},
	}

	showBadge := unreadCount > 0 && !quietMode
	const (
		badgeCX       = 25.5
		badgeCY       = 6.5
		badgeR        = 4.6
		badgeRingR    = 5.8
	)
	badgeCol := color.NRGBA{R: 0xf5, G: 0x9e, B: 0x0b, A: 0xff} // Warm amber for normal unread
	if hasVIP {
		badgeCol = color.NRGBA{R: 0xdc, G: 0x26, B: 0x26, A: 0xff} // Crisp red for VIP unread
	}
	white := color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	pocketTint := color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x38}

	for y := 0; y < iconSize; y++ {
		py := float64(y) + 0.5
		// Subtle vertical depth around #4f5bd5 (79, 91, 213).
		t := clamp01((py - 2.0) / 28.0)
		tileCol := color.NRGBA{
			R: lerpU8(0x57, 0x47, t),
			G: lerpU8(0x63, 0x52, t),
			B: lerpU8(0xde, 0xcc, t),
			A: 0xff,
		}

		for x := 0; x < iconSize; x++ {
			px := float64(x) + 0.5
			var dst color.NRGBA

			// 1. Indigo rounded-square background.
			tileDist := sdRoundedBox(px-cx, py-cy, tileHalf, tileHalf, tileRadius)
			if cov := clamp01(0.5 - tileDist); cov > 0 {
				c := tileCol
				c.A = uint8(math.Round(cov * 255))
				dst = blendOver(dst, c)
			}

			// 2. Subtle translucent fill inside the lower inbox tray pocket.
			boxDist := sdRoundedBox(px-cx, py-cy, boxHalf, boxHalf, boxRadius)
			if insideCov := clamp01(0.5 - boxDist); insideCov > 0 {
				divY := inboxDividerY(px)
				if py >= divY {
					pocketCov := insideCov * clamp01(py-divY+0.5)
					c := pocketTint
					c.A = uint8(math.Round(float64(pocketTint.A) * pocketCov))
					dst = blendOver(dst, c)
				}
			}

			// 3. Crisp white inbox rounded-square outline + divider polyline.
			boxOutlineDist := math.Abs(boxDist) - strokeHalf
			lineDist := sdPolyline(px, py, divider) - strokeHalf
			glyphDist := math.Min(boxOutlineDist, lineDist)
			if cov := clamp01(0.5 - glyphDist); cov > 0 {
				c := white
				c.A = uint8(math.Round(cov * 255))
				dst = blendOver(dst, c)
			}

			// 4. Optional top-right unread badge dot with subtle separation ring.
			if showBadge {
				d := math.Hypot(px-badgeCX, py-badgeCY)
				if ringCov := clamp01(badgeRingR + 0.5 - d); ringCov > 0 {
					ring := white
					ring.A = uint8(math.Round(ringCov * 255))
					dst = blendOver(dst, ring)
				}
				if dotCov := clamp01(badgeR + 0.5 - d); dotCov > 0 {
					dot := badgeCol
					dot.A = uint8(math.Round(dotCov * 255))
					dst = blendOver(dst, dot)
				}
			}

			img.SetNRGBA(x, y, dst)
		}
	}

	return img
}

// inboxDividerY returns the y coordinate of the inbox tray divider polyline at x.
func inboxDividerY(x float64) float64 {
	switch {
	case x <= 11.7:
		return 17.0
	case x < 13.3:
		return 17.0 + (x-11.7)/(13.3-11.7)*(19.6-17.0)
	case x <= 17.7:
		return 19.6
	case x < 19.3:
		return 19.6 - (x-17.7)/(19.3-17.7)*(19.6-17.0)
	default:
		return 17.0
	}
}

// sdRoundedBox computes signed distance from (px, py) to a centered rounded rectangle.
func sdRoundedBox(px, py, bx, by, r float64) float64 {
	qx := math.Abs(px) - (bx - r)
	qy := math.Abs(py) - (by - r)
	outX := math.Max(qx, 0)
	outY := math.Max(qy, 0)
	outside := math.Hypot(outX, outY)
	inside := math.Min(math.Max(qx, qy), 0)
	return outside + inside - r
}

func sdPolyline(px, py float64, pts [][2]float64) float64 {
	best := math.Inf(1)
	for i := 0; i+1 < len(pts); i++ {
		d := sdSegment(px, py, pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1])
		if d < best {
			best = d
		}
	}
	return best
}

func sdSegment(px, py, ax, ay, bx, by float64) float64 {
	pax, pay := px-ax, py-ay
	bax, bay := bx-ax, by-ay
	denom := bax*bax + bay*bay
	if denom == 0 {
		return math.Hypot(pax, pay)
	}
	h := clamp01((pax*bax + pay*bay) / denom)
	return math.Hypot(pax-bax*h, pay-bay*h)
}

func blendOver(dst, src color.NRGBA) color.NRGBA {
	if src.A == 0 {
		return dst
	}
	if src.A == 255 || dst.A == 0 {
		return src
	}
	sa := float64(src.A) / 255.0
	da := float64(dst.A) / 255.0
	outA := sa + da*(1-sa)
	if outA <= 0 {
		return color.NRGBA{}
	}
	blend := func(sc, dc uint8) uint8 {
		v := (float64(sc)*sa + float64(dc)*da*(1-sa)) / outA
		return uint8(math.Round(clamp(v, 0, 255)))
	}
	return color.NRGBA{
		R: blend(src.R, dst.R),
		G: blend(src.G, dst.G),
		B: blend(src.B, dst.B),
		A: uint8(math.Round(clamp(outA*255, 0, 255))),
	}
}

func lerpU8(a, b uint8, t float64) uint8 {
	return uint8(math.Round(float64(a) + (float64(b)-float64(a))*t))
}

func clamp01(v float64) float64 {
	return clamp(v, 0, 1)
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
