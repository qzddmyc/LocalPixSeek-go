package pixseek

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// 同一段文字必须给出同一个签名，否则文本索引会一直判定为过期。
func TestTextSignatureIsStable(t *testing.T) {
	text := "蓝色的渐变色块，安静冷调的海报背景"
	signature := TextSignature(text)
	if signature == "" || !strings.HasPrefix(signature, TextEncoderID+"#") {
		t.Fatalf("签名格式不对：%q", signature)
	}
	if again := TextSignature(text); again != signature {
		t.Fatalf("同一个文本得到两个签名：%q / %q", signature, again)
	}

	// 多余空白会被规范化吃掉，签名应当一致
	if TextSignature("  蓝色海报   blue   poster  ") != TextSignature("蓝色海报 blue poster") {
		t.Fatal("规范化后的等价文本签名不一致")
	}
	if TextSignature("暖橙色的抽象图形") == signature {
		t.Fatal("不同文本的签名不该相同")
	}
}

func TestTextSignatureForEmptyText(t *testing.T) {
	if got := TextSignature("   \n\t "); got != TextEncoderID+"#empty#0" {
		t.Fatalf("空文本签名 = %q", got)
	}
}

// CJK 走 1/2-gram，拉丁走整词 + 3-gram；停用词不参与。
func TestTermsOfCJKAndLatin(t *testing.T) {
	terms := TermsOf("蓝色海报 blue poster")
	found := map[string]bool{}
	for _, item := range terms {
		found[item.Term] = true
	}

	for _, want := range []string{"蓝", "色", "蓝色", "海报", "blue", "poster", "#blu"} {
		if !found[want] {
			t.Fatalf("缺少特征 %q，实际 %v", want, terms)
		}
	}
	if found["的"] {
		t.Fatal("停用词「的」不该进特征")
	}
	if found["the"] {
		t.Fatal("英文停用词不该进特征")
	}
}

// 词表按字典序排列，让落库的文本索引条目可读、可 diff。
func TestTermsOfIsSorted(t *testing.T) {
	terms := TermsOf("海报 poster 蓝色 blue")
	var previous string
	for index, item := range terms {
		if index > 0 && previous > item.Term {
			t.Fatalf("特征未排序：%q 在 %q 之后", item.Term, previous)
		}
		previous = item.Term
	}
}

func TestEncodeTextEmpty(t *testing.T) {
	info := EncodeText("的 了 在")
	if !info.Empty {
		t.Fatalf("全是停用词应判为空，实际 unique=%d", info.Unique)
	}
	if info.Normalized != "的 了 在" {
		t.Fatalf("规范化结果 = %q", info.Normalized)
	}
}

func TestEncodeTextProducesUnitVector(t *testing.T) {
	info := EncodeText("蓝色的渐变色块，安静冷调的海报背景")
	if info.Empty {
		t.Fatal("正常文本不该判为空")
	}
	if len(info.Vector) != TextDim {
		t.Fatalf("维度 = %d，期望 %d", len(info.Vector), TextDim)
	}
	if norm := NormOfVector(info.Vector); norm < 0.999 || norm > 1.001 {
		t.Fatalf("向量长度 = %v，期望 1", norm)
	}
}

// 查询词出现在描述里就该被高亮，且长的排前面。
func TestMatchedTerms(t *testing.T) {
	query := TermsOf("蓝色海报")
	got := MatchedTerms(query, "蓝色的渐变色块，安静冷调的海报背景")

	if !reflect.DeepEqual(got, []string{"海报", "蓝色"}) {
		t.Fatalf("高亮词 = %v，期望 [海报 蓝色]", got)
	}
	if terms := MatchedTerms(query, "暖橙色的抽象图形"); len(terms) != 0 {
		t.Fatalf("无关描述不该有高亮词：%v", terms)
	}
}

// 覆盖率把「查询里的权重有多少出现在描述里」量化出来，短查询落在长描述仍能满分。
func TestScoreTextPair(t *testing.T) {
	coverage, score := ScoreTextPair(1, 6, 20)
	if coverage != 1 {
		t.Fatalf("完全命中时覆盖率 = %v，期望 1", coverage)
	}
	if math.Abs(score-1) > 1e-9 {
		t.Fatalf("完全命中的综合分 = %v，期望 1", score)
	}

	coverage, score = ScoreTextPair(0, 3, 8)
	if coverage != 0 || score != 0 {
		t.Fatalf("余弦为 0 时不应有分数：coverage=%v score=%v", coverage, score)
	}
}
