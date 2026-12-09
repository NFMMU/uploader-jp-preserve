package api

import "testing"

func TestBuildMisskeyAnnouncement(t *testing.T) {
	got := buildMisskeyAnnouncement(
		"山田 太郎",
		"ゲーム",
		"作品コレクション",
		"東方Project",
		"https://example.invalid/artifacts/abc?utm_source=misskey",
	)
	want := "【保全決定 🎉】\n#山田 太郎 さんの(ゲーム)アップローダー「作品コレクション」を保全・ミラーリングしました！\n\n#東方Project #uploaderjp\nhttps://example.invalid/artifacts/abc?utm_source=misskey"
	if got != want {
		t.Fatalf("announcement = %q, want %q", got, want)
	}
}

func TestBuildMisskeyAnnouncementWithoutTag(t *testing.T) {
	got := buildMisskeyAnnouncement("配布者", "漫画", "作品", "", "https://example.invalid/")
	want := "【保全決定 🎉】\n#配布者 さんの(漫画)アップローダー「作品」を保全・ミラーリングしました！\n\n#uploaderjp\nhttps://example.invalid/"
	if got != want {
		t.Fatalf("announcement = %q, want %q", got, want)
	}
}

func TestSanitizeMisskeyTag(t *testing.T) {
	cases := map[string]string{
		"東方Project":   "東方Project",
		"#東方Project":  "東方Project",
		"＃東方 Project": "東方Project",
		"  a\tb\nc  ": "abc",
		"":            "",
	}
	for in, want := range cases {
		if got := sanitizeMisskeyTag(in); got != want {
			t.Errorf("sanitizeMisskeyTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeMisskeyField(t *testing.T) {
	got := sanitizeMisskeyField("  山田 \n 太郎\t")
	if got != "山田 太郎" {
		t.Fatalf("sanitizeMisskeyField = %q, want %q", got, "山田 太郎")
	}
}
