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

	designSize = 32.0
	supersamp  = 4
)

var appICOSizes = []int{16, 32, 48, 256}

// TrayLabels holds localized strings for the system tray menu and tooltip.
type TrayLabels struct {
	Status     string
	OpenWindow string
	SyncNow    string
	QuietMode  string
	Quit       string
	Tooltip    string
}

// RenderAppPNG renders the crisp 4x-supersampled Mattermost Helper application icon
// (indigo rounded square + bold white inbox mark, no unread badge) as a 32-bit RGBA PNG.
func RenderAppPNG(size int) []byte {
	if size <= 0 {
		size = 256
	}
	if size > 1024 {
		size = 1024
	}
	img := renderSupersampledIcon(size, false, false)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// RenderAppICO renders a multi-resolution (16/32/48/256px) Windows .ico container
// suitable for Explorer, taskbar, Alt+Tab, and window titlebar icons.
func RenderAppICO() []byte {
	return encodeMultiICO(appICOSizes, func(size int) []byte {
		return RenderAppPNG(size)
	})
}

// RenderICO renders a crisp 32x32 4x-supersampled Windows .ico container embedding a
// 32-bit RGBA PNG for the system tray. When unreadCount > 0 and quietMode is false,
// a sharp badge dot is drawn in the top-right corner (#dc2626 red for VIP items,
// #f59e0b warm amber for normal unread items).
func RenderICO(unreadCount int, hasVIP bool, quietMode bool) []byte {
	showBadge := unreadCount > 0 && !quietMode
	img := renderSupersampledIcon(iconSize, showBadge, hasVIP)

	var pngBuf bytes.Buffer
	// Encoding an in-memory 32x32 NRGBA image to bytes.Buffer cannot fail.
	_ = png.Encode(&pngBuf, img)
	return encodeICOFromPNGs([]icoFrame{{size: iconSize, png: pngBuf.Bytes()}})
}

type icoFrame struct {
	size int
	png  []byte
}

func encodeMultiICO(sizes []int, render func(size int) []byte) []byte {
	frames := make([]icoFrame, 0, len(sizes))
	for _, s := range sizes {
		frames = append(frames, icoFrame{
			size: s,
			png:  render(s),
		})
	}
	return encodeICOFromPNGs(frames)
}

func encodeICOFromPNGs(frames []icoFrame) []byte {
	headerLen := icoHeaderSize + len(frames)*icoDirEntrySize
	totalLen := headerLen
	for _, f := range frames {
		totalLen += len(f.png)
	}

	out := make([]byte, totalLen)

	// ICONDIR (6 bytes)
	binary.LittleEndian.PutUint16(out[0:2], 0)                  // Reserved (must be 0)
	binary.LittleEndian.PutUint16(out[2:4], 1)                  // Type (1 = ICO)
	binary.LittleEndian.PutUint16(out[4:6], uint16(len(frames))) // Image count

	offset := headerLen
	for i, f := range frames {
		entry := out[icoHeaderSize+i*icoDirEntrySize:]
		dim := byte(f.size)
		if f.size >= 256 {
			// Per ICO spec, 0 encodes 256 pixels.
			dim = 0
		}
		entry[0] = dim                                      // Width
		entry[1] = dim                                      // Height
		entry[2] = 0                                        // Color palette count (0 = >= 8bpp)
		entry[3] = 0                                        // Reserved
		binary.LittleEndian.PutUint16(entry[4:6], 1)        // Color planes
		binary.LittleEndian.PutUint16(entry[6:8], 32)       // Bits per pixel (32-bit RGBA)
		binary.LittleEndian.PutUint32(entry[8:12], uint32(len(f.png)))
		binary.LittleEndian.PutUint32(entry[12:16], uint32(offset))

		copy(out[offset:], f.png)
		offset += len(f.png)
	}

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

// samplePremul holds a premultiplied linear-alpha RGBA sample in [0, 1].
type samplePremul struct {
	r, g, b, a float64
}

func overPremul(dst samplePremul, r, g, b, a float64) samplePremul {
	if a <= 0 {
		return dst
	}
	if a >= 1 {
		return samplePremul{r: r, g: g, b: b, a: 1}
	}
	inv := 1.0 - a
	return samplePremul{
		r: r*a + dst.r*inv,
		g: g*a + dst.g*inv,
		b: b*a + dst.b*inv,
		a: a + dst.a*inv,
	}
}

// Inbox divider polyline in 32x32 design coordinates (matches the brand Inbox mark).
var inboxDivider = [][2]float64{
	{7.6, 17.0},
	{11.8, 17.0},
	{13.4, 19.6},
	{18.6, 19.6},
	{20.2, 17.0},
	{24.4, 17.0},
}

func renderSupersampledIcon(size int, showBadge bool, hasVIP bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	// Scale factor from output pixel space to canonical 32x32 design coordinates.
	scale := designSize / float64(size)
	// Subpixel AA smoothing half-width (half of one subpixel in design units).
	aaHalf := 0.5 * scale / float64(supersamp)
	invSamples := 1.0 / float64(supersamp*supersamp)

	var badgeR, badgeG, badgeB float64
	if hasVIP {
		// #dc2626 crisp red for VIP unread
		badgeR, badgeG, badgeB = 0xdc/255.0, 0x26/255.0, 0x26/255.0
	} else {
		// #f59e0b warm amber for normal unread
		badgeR, badgeG, badgeB = 0xf5/255.0, 0x9e/255.0, 0x0b/255.0
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var acc samplePremul
			for sy := 0; sy < supersamp; sy++ {
				py := (float64(y) + (float64(sy)+0.5)/float64(supersamp)) * scale
				for sx := 0; sx < supersamp; sx++ {
					px := (float64(x) + (float64(sx)+0.5)/float64(supersamp)) * scale
					s := sampleIconPoint(px, py, aaHalf, showBadge, badgeR, badgeG, badgeB)
					acc.r += s.r
					acc.g += s.g
					acc.b += s.b
					acc.a += s.a
				}
			}

			a := clamp01(acc.a * invSamples)
			if a <= 0 {
				continue
			}
			r := clamp01((acc.r * invSamples) / a)
			g := clamp01((acc.g * invSamples) / a)
			b := clamp01((acc.b * invSamples) / a)

			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(math.Round(r * 255.0)),
				G: uint8(math.Round(g * 255.0)),
				B: uint8(math.Round(b * 255.0)),
				A: uint8(math.Round(a * 255.0)),
			})
		}
	}

	return img
}

func sampleIconPoint(px, py, aaHalf float64, showBadge bool, badgeR, badgeG, badgeB float64) samplePremul {
	const (
		cx, cy     = 16.0, 16.0
		tileHalf   = 14.0
		tileRadius = 7.0

		// Bold white inbox rounded-square + tray divider polyline.
		boxHalf    = 8.4
		boxRadius  = 2.8
		strokeHalf = 1.2

		// Top-right unread badge dot + clean white separation ring.
		badgeCX    = 25.2
		badgeCY    = 6.8
		badgeRad   = 4.6
		badgeRingR = 6.0
	)

	var dst samplePremul

	// 1. Indigo rounded-square background (#4f5bd5 -> #3e4bc4 subtle diagonal/vertical gradient).
	tileDist := sdRoundedBox(px-cx, py-cy, tileHalf, tileHalf, tileRadius)
	if cov := edgeCoverage(tileDist, aaHalf); cov > 0 {
		t := clamp01(((py-2.0)*0.82 + (px-2.0)*0.18) / 28.0)
		tr := lerpF64(0x4f/255.0, 0x3e/255.0, t)
		tg := lerpF64(0x5b/255.0, 0x4b/255.0, t)
		tb := lerpF64(0xd5/255.0, 0xc4/255.0, t)
		dst = overPremul(dst, tr, tg, tb, cov)

		// Subtle crisp top inner sheen for polished Fluent/Win11 depth.
		if tileDist <= 0 && tileDist > -1.35 {
			rim := clamp01(1.0 - math.Abs(tileDist+0.55)/0.8)
			topBias := clamp01(1.0 - (py-2.0)/16.0)
			if sheen := rim * topBias * 0.14 * cov; sheen > 0 {
				dst = overPremul(dst, 1.0, 1.0, 1.0, sheen)
			}
		}
	}

	// 2. Subtle translucent white fill inside the lower inbox tray pocket.
	boxDist := sdRoundedBox(px-cx, py-cy, boxHalf, boxHalf, boxRadius)
	if insideCov := edgeCoverage(boxDist, aaHalf); insideCov > 0 {
		divY := inboxDividerY(px)
		if belowCov := edgeCoverage(divY-py, aaHalf); belowCov > 0 {
			dst = overPremul(dst, 1.0, 1.0, 1.0, 0.22*insideCov*belowCov)
		}
	}

	// 3. Bold crisp white inbox rounded-square outline + divider polyline.
	boxOutlineDist := math.Abs(boxDist) - strokeHalf
	lineDist := sdPolyline(px, py, inboxDivider) - strokeHalf
	glyphDist := math.Min(boxOutlineDist, lineDist)
	if cov := edgeCoverage(glyphDist, aaHalf); cov > 0 {
		dst = overPremul(dst, 1.0, 1.0, 1.0, cov)
	}

	// 4. Optional top-right unread badge dot with crisp white separation ring.
	if showBadge {
		d := math.Hypot(px-badgeCX, py-badgeCY)
		if ringCov := edgeCoverage(d-badgeRingR, aaHalf); ringCov > 0 {
			dst = overPremul(dst, 1.0, 1.0, 1.0, ringCov)
		}
		if dotCov := edgeCoverage(d-badgeRad, aaHalf); dotCov > 0 {
			dst = overPremul(dst, badgeR, badgeG, badgeB, dotCov)
		}
	}

	return dst
}

// edgeCoverage converts signed distance (negative inside, positive outside) into [0, 1] coverage.
func edgeCoverage(sd, aaHalf float64) float64 {
	if aaHalf <= 0 {
		if sd <= 0 {
			return 1
		}
		return 0
	}
	return clamp01(0.5 - sd/(2.0*aaHalf))
}

// inboxDividerY returns the y coordinate of the inbox tray divider polyline at x.
func inboxDividerY(x float64) float64 {
	switch {
	case x <= 11.8:
		return 17.0
	case x < 13.4:
		return 17.0 + (x-11.8)/(13.4-11.8)*(19.6-17.0)
	case x <= 18.6:
		return 19.6
	case x < 20.2:
		return 19.6 - (x-18.6)/(20.2-18.6)*(19.6-17.0)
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

func lerpF64(a, b, t float64) float64 {
	return a + (b-a)*t
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
