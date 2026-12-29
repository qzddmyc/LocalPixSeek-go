package pixseek

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"math"

	_ "image/gif"  // 注册 GIF 解码器
	_ "image/jpeg" // 注册 JPEG 解码器
	_ "image/png"  // 注册 PNG 解码器

	_ "golang.org/x/image/tiff" // 注册 TIFF 解码器
	_ "golang.org/x/image/webp" // 注册 WebP 解码器
)

/* ---------------------------------------------------------------- 颜色空间 */

// rgbToLab 把 sRGB 转成 CIELAB（D65 白点），与前端 encoder.js 逐行对应。
func rgbToLab(r, g, b uint8) (L, A, B float64) {
	lin := func(v uint8) float64 {
		x := float64(v) / 255
		if x <= 0.04045 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	R := lin(r)
	G := lin(g)
	Bc := lin(b)

	X := (R*0.4124 + G*0.3576 + Bc*0.1805) / 0.95047
	Y := R*0.2126 + G*0.7152 + Bc*0.0722
	Z := (R*0.0193 + G*0.1192 + Bc*0.9505) / 1.08883
	f := func(t float64) float64 {
		if t > 0.008856 {
			return math.Cbrt(t)
		}
		return 7.787*t + 16.0/116.0
	}
	fx, fy, fz := f(X), f(Y), f(Z)
	return 116*fy - 16, 500 * (fx - fy), 200 * (fy - fz)
}

// clampInt 把值限制在 [min, max]。
func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

/* ---------------------------------------------------------------- 编码器 */

// EncodeWholeVector 由采样数据算出 80 维整图向量。
//
//   - Block A（0–63）：Lab 的 L×a×b 三维直方图（4×4×4），Hellinger 归一化；
//   - Block B（64–79）：颜色统计 + 明暗 + 饱和度 + 形状，16 维。
//
// rgba 长度必须为 size × size × 4。每个采样点权重恒为 1，所以形状两项退化为常量：
// 实心度 1、纵横比 0.5。这与前端 encodeWholeVector 的行为一致，改动会破坏索引兼容性。
func EncodeWholeVector(rgba []uint8, size int) []float64 {
	cfg := EncoderConfigV1()
	total := size * size
	dims := make([]float64, VectorDim)
	if total == 0 || len(rgba) < total*4 {
		return dims
	}

	labL := make([]float64, total)
	labA := make([]float64, total)
	labB := make([]float64, total)

	var sumL, sumA, sumB, sumL2, sumA2, sumB2, sat float64
	var dark, bright int

	for index := 0; index < total; index++ {
		offset := index * 4
		L, A, B := rgbToLab(rgba[offset], rgba[offset+1], rgba[offset+2])
		labL[index], labA[index], labB[index] = L, A, B

		sumL += L
		sumA += A
		sumB += B
		sumL2 += L * L
		sumA2 += A * A
		sumB2 += B * B
		if L < 35 {
			dark++
		}
		if L > 88 {
			bright++
		}
		sat += math.Hypot(A, B)
	}

	n := float64(total)

	/*
	 * 直方图：slot = (il*BinsAB+ia)*BinsAB+ib。
	 *
	 * ⚠️ histW 只有 64 槽，slot >= 64 的累加必须被静默丢弃（前端 TypedArray 就是
	 * 这个行为），因此实际进入直方图的只有 L < 25 的那一档。这是既有索引的既定
	 * 语义，改动会让新旧向量对不上。
	 */
	histW := make([]float64, 64)
	var wA, wB, wAA, wBB float64
	for index := 0; index < total; index++ {
		L, A, B := labL[index], labA[index], labB[index]
		ia := clampInt(int(math.Floor(((A+128)/256)*float64(cfg.BinsAB))), 0, cfg.BinsAB-1)
		ib := clampInt(int(math.Floor(((B+128)/256)*float64(cfg.BinsAB))), 0, cfg.BinsAB-1)
		il := clampInt(int(math.Floor((L/100)*float64(cfg.BinsL))), 0, cfg.BinsL-1)
		if slot := (il*cfg.BinsAB+ia)*cfg.BinsAB + ib; slot < 64 {
			histW[slot]++
		}
		wA += A
		wB += B
		wAA += A * A
		wBB += B * B
	}
	sumW := n

	/* Block A（0–63）：Hellinger 归一化直方图 */
	var normA float64
	for index := 0; index < 64; index++ {
		value := math.Sqrt(histW[index] / sumW)
		dims[index] = value
		normA += value * value
	}
	normA = math.Sqrt(normA)
	if normA == 0 {
		normA = 1
	}

	/* Block B（64–79）：16 维统计 + 形状 */
	meanL := sumL / n
	meanA := sumA / n
	meanB := sumB / n
	stdL := math.Sqrt(math.Max(0, sumL2/n-meanL*meanL))
	stdA := math.Sqrt(math.Max(0, sumA2/n-meanA*meanA))
	stdB := math.Sqrt(math.Max(0, sumB2/n-meanB*meanB))
	meanWA := wA / sumW
	meanWB := wB / sumW

	blockB := [16]float64{
		sumW / n / cfg.BMeanScale,
		meanWA / 20,
		meanWB / 20,
		math.Sqrt(math.Max(0, wAA/sumW-meanWA*meanWA)) / cfg.BStdScale,
		math.Sqrt(math.Max(0, wBB/sumW-meanWB*meanWB)) / cfg.BStdScale,
		(meanL - 60) / 30,
		meanA / 18,
		meanB / 24,
		stdL / 20,
		stdA / 10,
		stdB / 12,
		float64(dark) / n,
		float64(bright) / n,
		sat / n / 40,
		1,   // 实心度：所有采样点都计入
		0.5, // 纵横比：正方形采样，min(2, 1) / 2
	}

	/* 两个 Block 各自 L2 归一化后按权重合成，再整体归一化 */
	var normB float64
	for _, value := range blockB {
		normB += value * value
	}
	normB = math.Sqrt(normB)
	if normB == 0 {
		normB = 1
	}

	for index := 0; index < 64; index++ {
		dims[index] = (dims[index] / normA) * cfg.WeightA
	}
	for index := 0; index < 16; index++ {
		dims[64+index] = (blockB[index] / normB) * cfg.WeightB
	}

	var norm float64
	for _, value := range dims {
		norm += value * value
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		norm = 1
	}
	for index := range dims {
		dims[index] /= norm
	}
	return dims
}

/* ------------------------------------------------------------- 采样 / 编码 */

// ImageInfo 是一次编码的完整结果。
type ImageInfo struct {
	Vector []float64
	Base64 string
	Width  int
	Height int
	Format string
}

// resizeFlattenWhite 把源图线性拉伸到 targetW×targetH，并把透明区域合成到白底。
//
// 双线性插值近似前端的 drawImage(..., 'high')：采样只到 256×256，
// 两种重采样核在颜色直方图上的差异可以忽略。
func resizeFlattenWhite(src image.Image, targetW, targetH int) []uint8 {
	bounds := src.Bounds()
	sw, sh := bounds.Dx(), bounds.Dy()
	out := make([]uint8, targetW*targetH*4)
	if sw == 0 || sh == 0 {
		return out
	}

	// 预先把源图转成 RGBA 并压白，避免在双重循环里反复做类型断言
	srcRGBA := make([]uint8, sw*sh*4)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			px := (y*sw + x) * 4
			alpha := float64(c.A) / 255
			srcRGBA[px] = uint8(math.Round(float64(c.R)*alpha + 255*(1-alpha)))
			srcRGBA[px+1] = uint8(math.Round(float64(c.G)*alpha + 255*(1-alpha)))
			srcRGBA[px+2] = uint8(math.Round(float64(c.B)*alpha + 255*(1-alpha)))
		}
	}

	at := func(x, y int) [3]float64 {
		o := (y*sw + x) * 4
		return [3]float64{float64(srcRGBA[o]), float64(srcRGBA[o+1]), float64(srcRGBA[o+2])}
	}

	for y := 0; y < targetH; y++ {
		sy := (float64(y)+0.5)*float64(sh)/float64(targetH) - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < targetW; x++ {
			sx := (float64(x)+0.5)*float64(sw)/float64(targetW) - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)

			p00, p10 := at(x0, y0), at(x1, y0)
			p01, p11 := at(x0, y1), at(x1, y1)
			w00 := (1 - fx) * (1 - fy)
			w10 := fx * (1 - fy)
			w01 := (1 - fx) * fy
			w11 := fx * fy
			o := (y*targetW + x) * 4
			for channel := 0; channel < 3; channel++ {
				value := w00*p00[channel] + w10*p10[channel] + w01*p01[channel] + w11*p11[channel]
				out[o+channel] = uint8(clampInt(int(math.Round(value)), 0, 255))
			}
			out[o+3] = 255
		}
	}
	return out
}

// EncodeImage 图片字节 → 可入库的编码结果。
//
// 对应前端的采样流水线：透明底压白 → 拉伸到 Sample 正方形 → 统计。
func EncodeImage(data []byte) (ImageInfo, error) {
	if len(data) == 0 {
		return ImageInfo{}, statusErr(400, "无法识别的图片：没有图片数据")
	}

	// 先只读文件头：解压炸弹在完整解码前就要拦下
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ImageInfo{}, statusErr(400, "无法识别的图片：%s", errorText(err))
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxInputPixels {
		return ImageInfo{}, statusErr(400, "图片像素过多（上限 %d）", MaxInputPixels)
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return ImageInfo{}, statusErr(400, "无法识别的图片：%s", errorText(err))
	}

	bounds := src.Bounds()
	vector := EncodeWholeVector(resizeFlattenWhite(src, Sample, Sample), Sample)
	return ImageInfo{
		Vector: vector,
		Base64: QuantizeVector(vector),
		Width:  bounds.Dx(),
		Height: bounds.Dy(),
		Format: format,
	}, nil
}

/* ---------------------------------------------------------------- 量化 */

// QuantizeVector 把向量量化到 int8（±127）再 base64，索引体积压到 1/4。
func QuantizeVector(vector []float64) string {
	buf := make([]byte, len(vector))
	for index, value := range vector {
		buf[index] = uint8(clampInt(int(math.Round(value*127)), -127, 127) & 0xff)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// DequantizeVector 把 base64（int8）还原成 float64 向量，读回后重新 L2 归一化。
func DequantizeVector(encoded string) []float64 {
	buf, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(buf) == 0 {
		return nil
	}
	vector := make([]float64, len(buf))
	var norm float64
	for index, raw := range buf {
		value := float64(raw)
		if raw > 127 {
			value = float64(int16(raw) - 256)
		}
		vector[index] = value / 127
		norm += vector[index] * vector[index]
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		norm = 1
	}
	for index := range vector {
		vector[index] /= norm
	}
	return vector
}

// Cosine 计算两个向量的余弦相似度。
func Cosine(left, right []float64) float64 {
	length := len(left)
	if len(right) < length {
		length = len(right)
	}
	var dot, normLeft, normRight float64
	for index := 0; index < length; index++ {
		dot += left[index] * right[index]
		normLeft += left[index] * left[index]
		normRight += right[index] * right[index]
	}
	if normLeft == 0 || normRight == 0 {
		return 0
	}
	return dot / (math.Sqrt(normLeft) * math.Sqrt(normRight))
}

// NormOfVector 返回向量的 L2 长度。
func NormOfVector(vector []float64) float64 {
	var sum float64
	for _, value := range vector {
		sum += value * value
	}
	return math.Sqrt(sum)
}
