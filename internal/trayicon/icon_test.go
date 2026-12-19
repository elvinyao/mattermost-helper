package trayicon

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func decodeICO(t *testing.T, data []byte) image.Image {
	t.Helper()

	if len(data) <= icoPayloadOffset {
		t.Fatalf("ico payload too short: %d bytes", len(data))
	}
	if got := binary.LittleEndian.Uint16(data[0:2]); got != 0 {
		t.Fatalf("ICONDIR.idReserved = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint16(data[2:4]); got != 1 {
		t.Fatalf("ICONDIR.idType = %d, want 1", got)
	}
	if got := binary.LittleEndian.Uint16(data[4:6]); got != 1 {
		t.Fatalf("ICONDIR.idCount = %d, want 1", got)
	}
	if data[6] != iconSize || data[7] != iconSize {
		t.Fatalf("ICONDIRENTRY dimensions = %dx%d, want %dx%d", data[6], data[7], iconSize, iconSize)
	}
	if got := binary.LittleEndian.Uint16(data[10:12]); got != 1 {
		t.Fatalf("ICONDIRENTRY.wPlanes = %d, want 1", got)
	}
	if got := binary.LittleEndian.Uint16(data[12:14]); got != 32 {
		t.Fatalf("ICONDIRENTRY.wBitCount = %d, want 32", got)
	}

	payloadSize := binary.LittleEndian.Uint32(data[14:18])
	payloadOffset := binary.LittleEndian.Uint32(data[18:22])
	if payloadOffset != icoPayloadOffset {
		t.Fatalf("ICONDIRENTRY.dwImageOffset = %d, want %d", payloadOffset, icoPayloadOffset)
	}
	if int(payloadOffset+payloadSize) != len(data) {
		t.Fatalf("ICONDIRENTRY size mismatch: offset(%d)+size(%d) != len(%d)", payloadOffset, payloadSize, len(data))
	}

	payload := data[payloadOffset:]
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if !bytes.HasPrefix(payload, pngMagic) {
		t.Fatalf("embedded payload missing PNG signature")
	}

	img, err := png.Decode(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != iconSize || b.Dy() != iconSize {
		t.Fatalf("decoded PNG size = %dx%d, want %dx%d", b.Dx(), b.Dy(), iconSize, iconSize)
	}
	return img
}

func toNRGBA(c color.Color) color.NRGBA {
	return color.NRGBAModel.Convert(c).(color.NRGBA)
}

func TestRenderICO_ValidHeaderAndVisualStates(t *testing.T) {
	cleanICO := RenderICO(0, false, false)
	unreadICO := RenderICO(3, false, false)
	vipICO := RenderICO(2, true, false)
	quietICO := RenderICO(5, true, true)
	cleanAgainICO := RenderICO(0, false, false)

	// Deterministic bytes allow systray icon handle caching without temp file churn.
	if !bytes.Equal(cleanICO, cleanAgainICO) {
		t.Fatal("RenderICO is not deterministic across identical calls")
	}
	// Quiet mode suppresses the badge completely.
	if !bytes.Equal(cleanICO, quietICO) {
		t.Fatal("quietMode=true should match 0-unread icon byte-for-byte")
	}
	// Zero unread never shows a badge even if hasVIP is true.
	if !bytes.Equal(cleanICO, RenderICO(0, true, false)) {
		t.Fatal("unreadCount=0 should never draw a badge even when hasVIP=true")
	}
	if bytes.Equal(cleanICO, unreadICO) {
		t.Fatal("unread icon must differ visually from 0-unread icon")
	}
	if bytes.Equal(unreadICO, vipICO) {
		t.Fatal("VIP unread icon must differ visually from normal unread icon")
	}

	cleanImg := decodeICO(t, cleanICO)
	unreadImg := decodeICO(t, unreadICO)
	vipImg := decodeICO(t, vipICO)
	_ = decodeICO(t, quietICO)

	// Corner pixel outside rounded square must be transparent.
	if corner := toNRGBA(cleanImg.At(0, 0)); corner.A != 0 {
		t.Fatalf("corner pixel (0,0) alpha = %d, want 0", corner.A)
	}

	// Interior indigo fill should be strongly blue-indigo.
	fill := toNRGBA(cleanImg.At(15, 11))
	if fill.A != 255 || fill.B <= fill.R || fill.B < 180 {
		t.Fatalf("expected indigo fill at (15,11), got %+v", fill)
	}

	// White inbox glyph stroke on top border of inner box (15,7) and notch (15,19).
	for _, pt := range [][2]int{{15, 7}, {15, 19}} {
		px := toNRGBA(cleanImg.At(pt[0], pt[1]))
		if px.A != 255 || px.R < 220 || px.G < 220 || px.B < 220 {
			t.Fatalf("expected crisp white inbox glyph pixel at (%d,%d), got %+v", pt[0], pt[1], px)
		}
	}

	// Top-right badge center (25,6): indigo when clean, amber when unread, red when VIP.
	cleanDot := toNRGBA(cleanImg.At(25, 6))
	unreadDot := toNRGBA(unreadImg.At(25, 6))
	vipDot := toNRGBA(vipImg.At(25, 6))

	if cleanDot.B <= cleanDot.R {
		t.Fatalf("clean icon (25,6) should be indigo, got %+v", cleanDot)
	}
	if unreadDot.R < 220 || unreadDot.G < 130 || unreadDot.B > 50 {
		t.Fatalf("normal unread badge at (25,6) should be warm amber (#f59e0b), got %+v", unreadDot)
	}
	if vipDot.R < 200 || vipDot.G > 60 || vipDot.B > 60 {
		t.Fatalf("VIP unread badge at (25,6) should be red (#dc2626), got %+v", vipDot)
	}
}

func TestFormatTrayLabels(t *testing.T) {
	tests := []struct {
		name       string
		lang       string
		replyCount int
		vipCount   int
		quiet      bool
		want       TrayLabels
	}{
		{
			name:       "zh with reply and VIP",
			lang:       "zh",
			replyCount: 3,
			vipCount:   1,
			quiet:      false,
			want: TrayLabels{
				Status:     "待回复 3 · VIP 1",
				OpenWindow: "打开主窗口",
				SyncNow:    "立即同步",
				QuietMode:  "静默模式",
				Quit:       "退出程序",
				Tooltip:    "Mattermost Helper (待回复 3)",
			},
		},
		{
			name:       "zh with reply only",
			lang:       "zh-CN",
			replyCount: 2,
			vipCount:   0,
			quiet:      false,
			want: TrayLabels{
				Status:     "待回复 2",
				OpenWindow: "打开主窗口",
				SyncNow:    "立即同步",
				QuietMode:  "静默模式",
				Quit:       "退出程序",
				Tooltip:    "Mattermost Helper (待回复 2)",
			},
		},
		{
			name:       "zh all clear",
			lang:       "zh",
			replyCount: 0,
			vipCount:   0,
			quiet:      false,
			want: TrayLabels{
				Status:     "全部清空",
				OpenWindow: "打开主窗口",
				SyncNow:    "立即同步",
				QuietMode:  "静默模式",
				Quit:       "退出程序",
				Tooltip:    "Mattermost Helper",
			},
		},
		{
			name:       "zh quiet mode suppresses count in tooltip",
			lang:       "zh",
			replyCount: 4,
			vipCount:   2,
			quiet:      true,
			want: TrayLabels{
				Status:     "待回复 4 · VIP 2",
				OpenWindow: "打开主窗口",
				SyncNow:    "立即同步",
				QuietMode:  "静默模式",
				Quit:       "退出程序",
				Tooltip:    "Mattermost Helper (静默模式)",
			},
		},
		{
			name:       "ja with reply and VIP",
			lang:       "ja",
			replyCount: 3,
			vipCount:   1,
			quiet:      false,
			want: TrayLabels{
				Status:     "要返信 3 · VIP 1",
				OpenWindow: "ウィンドウを開く",
				SyncNow:    "今すぐ同期",
				QuietMode:  "サイレントモード",
				Quit:       "終了",
				Tooltip:    "Mattermost Helper (要返信 3)",
			},
		},
		{
			name:       "ja all clear",
			lang:       "ja-JP",
			replyCount: 0,
			vipCount:   0,
			quiet:      false,
			want: TrayLabels{
				Status:     "未処理なし",
				OpenWindow: "ウィンドウを開く",
				SyncNow:    "今すぐ同期",
				QuietMode:  "サイレントモード",
				Quit:       "終了",
				Tooltip:    "Mattermost Helper",
			},
		},
		{
			name:       "ja quiet mode",
			lang:       "ja",
			replyCount: 2,
			vipCount:   0,
			quiet:      true,
			want: TrayLabels{
				Status:     "要返信 2",
				OpenWindow: "ウィンドウを開く",
				SyncNow:    "今すぐ同期",
				QuietMode:  "サイレントモード",
				Quit:       "終了",
				Tooltip:    "Mattermost Helper (サイレントモード)",
			},
		},
		{
			name:       "en with reply and VIP",
			lang:       "en",
			replyCount: 3,
			vipCount:   1,
			quiet:      false,
			want: TrayLabels{
				Status:     "Reply 3 · VIP 1",
				OpenWindow: "Open Window",
				SyncNow:    "Sync Now",
				QuietMode:  "Quiet Mode",
				Quit:       "Quit",
				Tooltip:    "Mattermost Helper (Reply 3)",
			},
		},
		{
			name:       "en fallback for empty lang and negative counts",
			lang:       "",
			replyCount: -2,
			vipCount:   -1,
			quiet:      false,
			want: TrayLabels{
				Status:     "All clear",
				OpenWindow: "Open Window",
				SyncNow:    "Sync Now",
				QuietMode:  "Quiet Mode",
				Quit:       "Quit",
				Tooltip:    "Mattermost Helper",
			},
		},
		{
			name:       "en quiet mode",
			lang:       "en-US",
			replyCount: 5,
			vipCount:   0,
			quiet:      true,
			want: TrayLabels{
				Status:     "Reply 5",
				OpenWindow: "Open Window",
				SyncNow:    "Sync Now",
				QuietMode:  "Quiet Mode",
				Quit:       "Quit",
				Tooltip:    "Mattermost Helper (Quiet Mode)",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatTrayLabels(tc.lang, tc.replyCount, tc.vipCount, tc.quiet)
			if got != tc.want {
				t.Fatalf("FormatTrayLabels(%q, %d, %d, %v) = %+v, want %+v",
					tc.lang, tc.replyCount, tc.vipCount, tc.quiet, got, tc.want)
			}
		})
	}
}
