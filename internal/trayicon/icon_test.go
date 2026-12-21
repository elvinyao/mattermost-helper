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

func TestRenderAppPNG(t *testing.T) {
	png256 := RenderAppPNG(256)
	img, err := png.Decode(bytes.NewReader(png256))
	if err != nil {
		t.Fatalf("RenderAppPNG(256) failed png.Decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Fatalf("RenderAppPNG(256) bounds = %dx%d, want 256x256", b.Dx(), b.Dy())
	}

	// Deterministic output.
	if !bytes.Equal(png256, RenderAppPNG(256)) {
		t.Fatal("RenderAppPNG is not deterministic")
	}

	// Corner is transparent, interior is indigo, inbox stroke is pure white.
	if corner := toNRGBA(img.At(0, 0)); corner.A != 0 {
		t.Fatalf("256px corner (0,0) alpha = %d, want 0", corner.A)
	}
	fill := toNRGBA(img.At(128, 92))
	if fill.A != 255 || fill.B <= fill.R || fill.B < 180 {
		t.Fatalf("256px interior (128,92) should be indigo, got %+v", fill)
	}
	stroke := toNRGBA(img.At(128, 61))
	if stroke.A != 255 || stroke.R < 245 || stroke.G < 245 || stroke.B < 245 {
		t.Fatalf("256px top inbox stroke (128,61) should be crisp white, got %+v", stroke)
	}

	// Non-positive size defaults safely to 256.
	if !bytes.Equal(png256, RenderAppPNG(0)) {
		t.Fatal("RenderAppPNG(0) should default to 256x256")
	}
}

func TestRenderAppICO_MultiSizeContainer(t *testing.T) {
	ico := RenderAppICO()
	wantSizes := []int{16, 32, 48, 256}
	minHeader := icoHeaderSize + len(wantSizes)*icoDirEntrySize
	if len(ico) <= minHeader {
		t.Fatalf("RenderAppICO too short: %d bytes", len(ico))
	}
	if got := binary.LittleEndian.Uint16(ico[0:2]); got != 0 {
		t.Fatalf("ICONDIR.idReserved = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint16(ico[2:4]); got != 1 {
		t.Fatalf("ICONDIR.idType = %d, want 1", got)
	}
	if got := binary.LittleEndian.Uint16(ico[4:6]); int(got) != len(wantSizes) {
		t.Fatalf("ICONDIR.idCount = %d, want %d", got, len(wantSizes))
	}

	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for i, wantSize := range wantSizes {
		entry := ico[icoHeaderSize+i*icoDirEntrySize:]
		wantDim := byte(wantSize)
		if wantSize == 256 {
			wantDim = 0
		}
		if entry[0] != wantDim || entry[1] != wantDim {
			t.Fatalf("frame[%d] ICONDIRENTRY dim = %dx%d, want %dx%d", i, entry[0], entry[1], wantDim, wantDim)
		}
		if got := binary.LittleEndian.Uint16(entry[6:8]); got != 32 {
			t.Fatalf("frame[%d] wBitCount = %d, want 32", i, got)
		}
		sz := binary.LittleEndian.Uint32(entry[8:12])
		off := binary.LittleEndian.Uint32(entry[12:16])
		if int(off+sz) > len(ico) {
			t.Fatalf("frame[%d] out of bounds: off=%d sz=%d len=%d", i, off, sz, len(ico))
		}
		payload := ico[off : off+sz]
		if !bytes.HasPrefix(payload, pngMagic) {
			t.Fatalf("frame[%d] missing PNG signature", i)
		}
		img, err := png.Decode(bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("frame[%d] png.Decode failed: %v", i, err)
		}
		if b := img.Bounds(); b.Dx() != wantSize || b.Dy() != wantSize {
			t.Fatalf("frame[%d] decoded size = %dx%d, want %dx%d", i, b.Dx(), b.Dy(), wantSize, wantSize)
		}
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
