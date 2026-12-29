package pixseek

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"testing"
)

// encodePNG 把纯色方块编成 PNG，作为编码器与检索的固定输入。
func encodePNG(t *testing.T, width, height int, fill color.RGBA) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			canvas.SetRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		t.Fatalf("编码 PNG 失败：%v", err)
	}
	return buf.Bytes()
}

// 同一张图两次编码必须得到完全一样的向量，否则索引无法复用。
func TestEncodeImageIsDeterministic(t *testing.T) {
	data := encodePNG(t, 96, 64, color.RGBA{R: 40, G: 90, B: 200, A: 255})

	first, err := EncodeImage(data)
	if err != nil {
		t.Fatalf("首次编码失败：%v", err)
	}
	second, err := EncodeImage(data)
	if err != nil {
		t.Fatalf("再次编码失败：%v", err)
	}

	if first.Base64 != second.Base64 {
		t.Fatal("两次编码的量化向量不一致")
	}
	if len(first.Vector) != VectorDim {
		t.Fatalf("向量维度 = %d，期望 %d", len(first.Vector), VectorDim)
	}
	if first.Width != 96 || first.Height != 64 || first.Format != "png" {
		t.Fatalf("图片元信息 = %d×%d/%s", first.Width, first.Height, first.Format)
	}
	if norm := NormOfVector(first.Vector); math.Abs(norm-1) > 1e-9 {
		t.Fatalf("向量长度 = %v，期望 1", norm)
	}
}

// 量化会被来回用到索引里，必须能还原到可比较的向量。
func TestQuantizeRoundTripKeepsCosine(t *testing.T) {
	info, err := EncodeImage(encodePNG(t, 32, 32, color.RGBA{R: 200, G: 60, B: 30, A: 255}))
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}

	decoded := DequantizeVector(info.Base64)
	if len(decoded) != VectorDim {
		t.Fatalf("反量化维度 = %d，期望 %d", len(decoded), VectorDim)
	}
	if similarity := Cosine(info.Vector, decoded); similarity < 0.99 {
		t.Fatalf("量化往返后余弦 = %v，期望接近 1", similarity)
	}
}

// 纯蓝与纯红应当明显不像，这是阈值判定的基础。
func TestCosineSeparatesDifferentImages(t *testing.T) {
	blue, err := EncodeImage(encodePNG(t, 64, 64, color.RGBA{R: 20, G: 40, B: 220, A: 255}))
	if err != nil {
		t.Fatalf("编码蓝色失败：%v", err)
	}
	red, err := EncodeImage(encodePNG(t, 64, 64, color.RGBA{R: 230, G: 30, B: 20, A: 255}))
	if err != nil {
		t.Fatalf("编码红色失败：%v", err)
	}

	if similarity := Cosine(blue.Vector, red.Vector); similarity > 0.9 {
		t.Fatalf("蓝红余弦 = %v，期望明显小于 1", similarity)
	}
}

func TestEncodeImageRejectsUndecodableInput(t *testing.T) {
	if _, err := EncodeImage([]byte("not an image")); err == nil {
		t.Fatal("期望拒绝非图片数据")
	}
}
