package pixseek

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
)

/* ---------------------------------------------------------------- 随机数 */

// mulberry32 是确定性的 32 位 PRNG：同一个 seed 永远画出同一张图。
//
// 运算顺序必须与前端 core.js 的 mulberry32 逐位一致，否则同参数的
// 「前后端生成图」就不再是同一张图了。
func mulberry32(seed uint32) func() float64 {
	state := seed
	return func() float64 {
		state += 0x6d2b79f5
		t := state
		t = imul32(t^(t>>15), t|1)
		t ^= t + imul32(t^(t>>7), t|61)
		return float64(t^(t>>14)) / 4294967296
	}
}

// imul32 模拟 JS 的 Math.imul：32 位有符号乘法取低 32 位。
func imul32(a, b uint32) uint32 { return a * b }

// randomUint32 用于「没填参数时交给随机」的分支。
func randomUint32() uint32 { return rand.Uint32() }

/* ---------------------------------------------------------------- 颜色 */

// hslToRGB 把 HSL（h 任意、s / l 为 0–100）转成 sRGB 三通道。
//
// 与前端 hslToHex 对齐：s / l 只截断不四舍五入（clampInt 语义），
// 只有最后的通道值才 Math.round。
func hslToRGB(h, s, l float64) (uint8, uint8, uint8) {
	hue := math.Mod(math.Mod(h, 360)+360, 360)
	sat := float64(clampInt(int(s), 0, 100)) / 100
	light := float64(clampInt(int(l), 0, 100)) / 100

	c := (1 - math.Abs(2*light-1)) * sat
	x := c * (1 - math.Abs(math.Mod(hue/60, 2)-1))
	m := light - c/2

	var table [3]float64
	switch int(math.Floor(hue/60)) % 6 {
	case 0:
		table = [3]float64{c, x, 0}
	case 1:
		table = [3]float64{x, c, 0}
	case 2:
		table = [3]float64{0, c, x}
	case 3:
		table = [3]float64{0, x, c}
	case 4:
		table = [3]float64{x, 0, c}
	default:
		table = [3]float64{c, 0, x}
	}

	toByte := func(value float64) uint8 {
		return uint8(clampInt(int(math.Round((value+m)*255)), 0, 255))
	}
	return toByte(table[0]), toByte(table[1]), toByte(table[2])
}

/* ------------------------------------------------------------ 参数校验 */

// mulberrySeed 把用户 seed 与常量异或，得到画图用的初始状态。
const mulberrySeed = 0x9e3779b9

// generateShape 是一个待绘制的色块。
type generateShape struct {
	cx, cy, radius int
	rotated        bool
	degrees        int
	r, g, b        uint8
	opacity        float64
}

// IsAbsent 判断 JSON 值是否算「没填」：null、缺失、空白字符串都算。
func IsAbsent(value any) bool {
	if value == nil {
		return true
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) == ""
	case json.Number:
		return strings.TrimSpace(typed.String()) == ""
	}
	return false
}

// normalizeIntOption 把 JSON 值解析成 [min, max] 内的整数；absent 时返回 fallback。
func normalizeIntOption(value any, min, max int64, label string, fallback int64) (int64, error) {
	if IsAbsent(value) {
		return fallback, nil
	}

	var text string
	switch typed := value.(type) {
	case string:
		text = strings.TrimSpace(typed)
	case json.Number:
		text = strings.TrimSpace(typed.String())
	case float64:
		if math.IsInf(typed, 0) || math.IsNaN(typed) || typed != math.Trunc(typed) {
			return 0, statusErr(400, "%s必须是整数", label)
		}
		text = strconv.FormatInt(int64(typed), 10)
	case int:
		text = strconv.Itoa(typed)
	case int64:
		text = strconv.FormatInt(typed, 10)
	default:
		return 0, statusErr(400, "%s必须是整数", label)
	}

	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, statusErr(400, "%s必须是整数", label)
	}
	if parsed < min || parsed > max {
		return 0, statusErr(400, "%s需在 %d–%d 之间", label, min, max)
	}
	return parsed, nil
}

// GenerateParams 是生成图的解析后参数。
type GenerateParams struct {
	Seed uint32
	Hue  int
	Size int
}

// NormalizeGenerateParams 解析并校验生成图参数；留空的项走随机或默认值。
func NormalizeGenerateParams(seed, hue, size any) (GenerateParams, error) {
	rawSeed, err := normalizeIntOption(seed, 0, int64(GenerateLimits.SeedMax), "种子", int64(randomUint32()))
	if err != nil {
		return GenerateParams{}, err
	}
	rawHue, err := normalizeIntOption(hue, 0, int64(GenerateLimits.HueMax), "色相", int64(randomUint32()%360))
	if err != nil {
		return GenerateParams{}, err
	}
	rawSize, err := normalizeIntOption(size, int64(GenerateLimits.SizeMin), int64(GenerateLimits.SizeMax), "尺寸", int64(GenerateLimits.SizeDefault))
	if err != nil {
		return GenerateParams{}, err
	}
	return GenerateParams{Seed: uint32(rawSeed), Hue: int(rawHue), Size: int(rawSize)}, nil
}

/* ------------------------------------------------------------------ 绘制 */

// DrawTestImage 按 seed / hue / size 画一张渐变底 + 若干色块的 PNG。
//
// 形状与配色规则照抄前端 drawTestImage，随机数调用顺序也完全一致。
func DrawTestImage(params GenerateParams) ([]byte, error) {
	size := params.Size
	rng := mulberry32(params.Seed ^ mulberrySeed)

	br, bg, bb := hslToRGB(float64(params.Hue), 46+rng()*24, 26+rng()*20)
	ar, ag, ab := hslToRGB(float64(params.Hue)+150+rng()*60, 62+rng()*30, 52+rng()*24)

	count := 3 + int(math.Floor(rng()*4))
	shapes := make([]generateShape, 0, count)
	for index := 0; index < count; index++ {
		shape := generateShape{
			cx:      int(math.Round(float64(size) * (0.15 + rng()*0.7))),
			cy:      int(math.Round(float64(size) * (0.15 + rng()*0.7))),
			radius:  int(math.Round(float64(size) * (0.06 + rng()*0.22))),
			rotated: rng() < 0.45,
		}
		shape.r, shape.g, shape.b = hslToRGB(
			float64(params.Hue)+float64(index)*47+rng()*40,
			58+rng()*32,
			42+rng()*34,
		)
		// 先按 toFixed(2) 截断再参与混合，保持与前端一致的透明度
		shape.opacity = math.Round((0.55+rng()*0.4)*100) / 100
		shape.degrees = int(math.Round(rng() * 90))
		shapes = append(shapes, shape)
	}

	canvas := image.NewRGBA(image.Rect(0, 0, size, size))

	// 线性渐变：沿 (0,0) → (size,size) 的对角线
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			t := float64(x+y) / (2 * float64(size))
			canvas.SetRGBA(x, y, color.RGBA{
				R: lerpByte(br, ar, t),
				G: lerpByte(bg, ag, t),
				B: lerpByte(bb, ab, t),
				A: 255,
			})
		}
	}

	for _, shape := range shapes {
		if shape.radius <= 0 {
			continue
		}
		if shape.rotated {
			paintRotatedRoundedRect(canvas, shape)
		} else {
			paintCircle(canvas, shape)
		}
	}

	// 最后描一圈半透明白色边框
	inset := int(math.Round(float64(size) * 0.04))
	side := int(math.Round(float64(size) * 0.92))
	lineWidth := int(math.Round(float64(size) / 128))
	if lineWidth < 1 {
		lineWidth = 1
	}
	paintStrokeRect(canvas, inset, inset, side, side, lineWidth, 0.35)

	var buffer bytes.Buffer
	if err := png.Encode(&buffer, canvas); err != nil {
		return nil, statusErr(500, "测试图编码失败：%s", errorText(err))
	}
	return buffer.Bytes(), nil
}

// lerpByte 在两个通道值之间做线性插值。
func lerpByte(from, to uint8, t float64) uint8 {
	if t <= 0 {
		return from
	}
	if t >= 1 {
		return to
	}
	return uint8(clampInt(int(math.Round(float64(from)+(float64(to)-float64(from))*t)), 0, 255))
}

// blendPixel 以 source-over 语义把颜色叠到不透明底图上。
func blendPixel(canvas *image.RGBA, x, y int, r, g, b uint8, alpha float64) {
	if alpha <= 0 {
		return
	}
	if alpha > 1 {
		alpha = 1
	}
	current := canvas.RGBAAt(x, y)
	canvas.SetRGBA(x, y, color.RGBA{
		R: lerpByte(current.R, r, alpha),
		G: lerpByte(current.G, g, alpha),
		B: lerpByte(current.B, b, alpha),
		A: 255,
	})
}

// paintCircle 画一个实心圆。
func paintCircle(canvas *image.RGBA, shape generateShape) {
	bounds := canvas.Bounds()
	radius := float64(shape.radius)
	radius2 := radius * radius
	for y := shape.cy - shape.radius; y <= shape.cy+shape.radius; y++ {
		for x := shape.cx - shape.radius; x <= shape.cx+shape.radius; x++ {
			if !image.Pt(x, y).In(bounds) {
				continue
			}
			dx := float64(x - shape.cx)
			dy := float64(y - shape.cy)
			if dx*dx+dy*dy <= radius2 {
				blendPixel(canvas, x, y, shape.r, shape.g, shape.b, shape.opacity)
			}
		}
	}
}

// paintRotatedRoundedRect 画一个绕中心旋转的圆角矩形。
func paintRotatedRoundedRect(canvas *image.RGBA, shape generateShape) {
	bounds := canvas.Bounds()
	radius := float64(shape.radius)
	corner := radius * 0.35
	radians := float64(shape.degrees) * math.Pi / 180
	sin, cos := math.Sin(radians), math.Cos(radians)

	span := int(math.Ceil(radius * math.Sqrt2))
	for y := shape.cy - span; y <= shape.cy+span; y++ {
		for x := shape.cx - span; x <= shape.cx+span; x++ {
			if !image.Pt(x, y).In(bounds) {
				continue
			}
			dx := float64(x - shape.cx)
			dy := float64(y - shape.cy)
			// 逆变换回未旋转的局部坐标
			localX := dx*cos + dy*sin
			localY := -dx*sin + dy*cos
			if insideRoundedRect(localX, localY, radius, corner) {
				blendPixel(canvas, x, y, shape.r, shape.g, shape.b, shape.opacity)
			}
		}
	}
}

// insideRoundedRect 判断点是否落在以原点为中心、半边长 radius 的圆角矩形内。
func insideRoundedRect(x, y, radius, corner float64) bool {
	absX, absY := math.Abs(x), math.Abs(y)
	if absX > radius || absY > radius {
		return false
	}
	inner := radius - corner
	if absX <= inner || absY <= inner {
		return true
	}
	dx := absX - inner
	dy := absY - inner
	return dx*dx+dy*dy <= corner*corner
}

// paintStrokeRect 描一个线宽为 lineWidth 的矩形边框（线以路径为中心）。
func paintStrokeRect(canvas *image.RGBA, x, y, width, height, lineWidth int, alpha float64) {
	bounds := canvas.Bounds()
	half := lineWidth / 2

	left, top := x-half, y-half
	right, bottom := x+width+half, y+height+half
	innerLeft, innerTop := x+half, y+half
	innerRight, innerBottom := x+width-half, y+height-half

	between := func(value, low, high int) bool { return value >= low && value < high }

	for py := top; py <= bottom; py++ {
		for px := left; px <= right; px++ {
			if !image.Pt(px, py).In(bounds) {
				continue
			}
			inBorder := between(px, left, right+1) && between(py, top, bottom+1) &&
				!(between(px, innerLeft, innerRight) && between(py, innerTop, innerBottom))
			if inBorder {
				blendPixel(canvas, px, py, 255, 255, 255, alpha)
			}
		}
	}
}
