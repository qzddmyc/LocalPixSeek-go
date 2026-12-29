package pixseek

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

// 单个候选没有可比较的分布，阈值必须退回到绝对下限，否则唯一分数永远过不了线。
func TestRelativeThresholdSingleCandidate(t *testing.T) {
	if got := RelativeThreshold([]float64{0.42}, 0.55); got != 0.55 {
		t.Fatalf("单候选阈值 = %v，期望 0.55", got)
	}
	if got := RelativeThreshold(nil, 0.3); got != 0.3 {
		t.Fatalf("空候选阈值 = %v，期望 0.3", got)
	}
}

// 相对阈值只会在绝对下限之上抬升，不会把下限压下去。
func TestRelativeThresholdNeverBelowBase(t *testing.T) {
	// 均值 0.89 + 0.6×(0.9−0.89) = 0.896，抬到分布高位
	if got := RelativeThreshold([]float64{0.9, 0.88}, 0.55); math.Abs(got-0.896) > 1e-9 {
		t.Fatalf("高分集中时阈值 = %v，期望 0.896", got)
	}
	// 均值 0.2 + 0.6×(0.3−0.2) = 0.26，低于下限，取下限
	if got := RelativeThreshold([]float64{0.1, 0.3}, 0.55); got != 0.55 {
		t.Fatalf("低分分布时阈值 = %v，期望 0.55", got)
	}
}

// 文件名既要挡住路径穿越，也要保留中文与空格，且长名字不能切出非法 UTF-8。
func TestSafeFileName(t *testing.T) {
	cases := map[string]string{
		"../../../etc/passwd":   "passwd",
		`C:\Users\me\photo.jpg`: "photo.jpg",
		"我的照片 (1).jpg":          "我的照片 (1).jpg",
		"a:b*c?.png":            "a_b_c_.png",
		"":                      "",
	}
	for input, want := range cases {
		got := SafeFileName(input)
		if got != want {
			t.Fatalf("SafeFileName(%q) = %q，期望 %q", input, got, want)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("SafeFileName(%q) 产出非法 UTF-8：%q", input, got)
		}
	}

	long := strings.Repeat("图", 200) + ".jpg"
	if got := SafeFileName(long); !utf8.ValidString(got) || len([]rune(got)) != 160 {
		t.Fatalf("超长中文名截断结果 = %q（%d 个字符），期望 160 个合法字符", got, len([]rune(got)))
	}
}

// 只有白名单扩展名的干净文件名才算可入库的图片名。
func TestIsLibraryFileName(t *testing.T) {
	if !IsLibraryFileName("photo.jpg") {
		t.Fatal("photo.jpg 应被接受")
	}
	if !IsLibraryFileName("PHOTO.JPEG") {
		t.Fatal("大写扩展名应被接受")
	}
	if IsLibraryFileName("../photo.jpg") {
		t.Fatal("带路径的名字应被拒绝")
	}
	if IsLibraryFileName("notes.txt") {
		t.Fatal("非图片扩展名应被拒绝")
	}
}
