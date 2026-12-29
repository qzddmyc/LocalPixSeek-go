package pixseek

import "fmt"

/* ------------------------------------------------------------------ 常量 */

// EncoderConfig 是图片编码器参数的快照。
//
// ⚠️ 任一字段变化都必须同步提升 Version 并换掉 EncoderID，否则两套向量会落在不同
// 尺度上，余弦比较会失真（索引里存了这份快照，加载时会做一致性校验）。
type EncoderConfig struct {
	Version    int     `json:"version"`
	Sample     int     `json:"sample"`
	BinsAB     int     `json:"binsAB"`
	BinsL      int     `json:"binsL"`
	Hist       string  `json:"hist"`
	WeightA    float64 `json:"weightA"`
	WeightB    float64 `json:"weightB"`
	BMeanScale float64 `json:"bMeanScale"`
	BStdScale  float64 `json:"bStdScale"`
}

const (
	// VectorDim 是整图向量维度。
	VectorDim = 80
	// EncoderID 是编码器指纹，写进索引并在加载时校验。
	EncoderID = "lab3d-80d-v1"

	// Sample 是采样边长：原图直接拉伸到这个正方形再统计。
	Sample = 256

	// BinsAB 是 a / b 直方图档数。
	BinsAB = 8
	// BinsL 是 L 直方图档数。
	BinsL = 4

	// IndexSchema 是索引文档的 schema 版本。
	IndexSchema = 1

	// MaxInputPixels 是解码像素上限，防止解压炸弹。
	MaxInputPixels = 64 * 1024 * 1024

	// DefaultMaxBytes 是单张图片体积上限（字节）。
	DefaultMaxBytes = 30 * 1024 * 1024
)

// EncoderConfigV1 返回当前图片编码器参数快照。
func EncoderConfigV1() EncoderConfig {
	return EncoderConfig{
		Version:    1,
		Sample:     Sample,
		BinsAB:     BinsAB,
		BinsL:      BinsL,
		Hist:       "3d",
		WeightA:    0.35,
		WeightB:    1.4,
		BMeanScale: 20,
		BStdScale:  8,
	}
}

// SearchDefaults 是图搜图的默认参数。
var SearchDefaults = struct {
	Limit    int
	MinScore float64
}{Limit: 12, MinScore: 0.55}

// TextSearchDefaults 是文搜图的默认参数。
//
// 文本向量的余弦结构与图片不同（同一句话几乎完全重合、不同描述多为 0.1–0.4），
// 因此阈值单独标定，不与图搜图的 0.55 共用。
var TextSearchDefaults = struct {
	Limit    int
	MinScore float64
}{Limit: 12, MinScore: 0.32}

// GenerateLimits 是生成图参数的取值范围，与界面校验共用。
var GenerateLimits = struct {
	SeedMax     uint32
	HueMax      int
	SizeMin     int
	SizeMax     int
	SizeDefault int
}{SeedMax: 0xffffffff, HueMax: 359, SizeMin: 64, SizeMax: 2048, SizeDefault: 512}

// FormatToExt 是真实解码格式 → 落盘扩展名。
var FormatToExt = map[string]string{
	"jpeg": ".jpg",
	"png":  ".png",
	"webp": ".webp",
	"gif":  ".gif",
	"tiff": ".tiff",
}

// LibraryExtensions 是允许入库的扩展名（真实格式由魔数嗅探，扩展名只用于展示）。
var LibraryExtensions = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".gif": true, ".tiff": true, ".tif": true,
}

// ExtToMime 是落盘扩展名 → Content-Type。
var ExtToMime = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".gif":  "image/gif",
	".tiff": "image/tiff",
	".tif":  "image/tiff",
}

// MaxSearchLimit 是返回上限的硬性上界。
const MaxSearchLimit = 40

/* ------------------------------------------------------------------ 错误 */

// StatusError 带 HTTP 状态码的业务错误。
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// statusErr 构造一个带状态码的错误。
func statusErr(code int, format string, args ...any) error {
	return &StatusError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// errorText 把 error 转成可展示的文案。
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
