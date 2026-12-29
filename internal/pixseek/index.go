package pixseek

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

/* ---------------------------------------------------------------- 文档结构 */

// IndexEncoder 是索引文档里记录的图片编码器指纹。
type IndexEncoder struct {
	ID     string        `json:"id"`
	Dim    int           `json:"dim"`
	Config EncoderConfig `json:"config"`
}

// IndexEntry 是一条图片索引记录，以文件名为主键。
//
// Signature 由 FileSignature 算出：文件名、字节数、修改时间任意一项变化都会让它
// 失配，重建索引时据此决定复用还是重新编码。
type IndexEntry struct {
	File      string `json:"file"`
	Vector    string `json:"vector"`
	Signature string `json:"signature"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Format    string `json:"format"`
	AddedAt   string `json:"addedAt"`
}

// IndexDoc 是图片索引文档。
type IndexDoc struct {
	Schema  int          `json:"schema"`
	Encoder IndexEncoder `json:"encoder"`
	BuiltAt *string      `json:"builtAt"`
	Count   int          `json:"count"`
	Entries []IndexEntry `json:"entries"`
}

// TextEncoderMeta 是索引文档里记录的文本编码器指纹。
type TextEncoderMeta struct {
	ID     string         `json:"id"`
	Dim    int            `json:"dim"`
	Config map[string]any `json:"config"`
}

// TextIndexEntry 是一条文本索引记录。
//
// Norm 是量化前的向量长度，检索时用来算查询覆盖率，所以必须一起落盘。
type TextIndexEntry struct {
	File      string   `json:"file"`
	Vector    string   `json:"vector"`
	Norm      float64  `json:"norm"`
	Terms     []string `json:"terms"`
	Signature string   `json:"signature"`
	UpdatedAt string   `json:"updatedAt"`
}

// TextIndexDoc 是文本索引文档，与图片索引各自独立。
type TextIndexDoc struct {
	Schema  int              `json:"schema"`
	Encoder TextEncoderMeta  `json:"encoder"`
	BuiltAt *string          `json:"builtAt"`
	Count   int              `json:"count"`
	Entries []TextIndexEntry `json:"entries"`
}

// DescriptionEntry 是某张图的描述文本。
type DescriptionEntry struct {
	Text      string `json:"text"`
	UpdatedAt string `json:"updatedAt"`
}

// DescriptionDoc 记录所有图片的描述；描述存在这里而不写进图片元信息，
// 这样图片目录始终是干净的「只有图片文件」。
type DescriptionDoc struct {
	Schema  int                         `json:"schema"`
	Entries map[string]DescriptionEntry `json:"entries"`
}

// LoadInfo 描述一份索引文档的加载结论。
type LoadInfo struct {
	Exists     bool
	Compatible bool
	Reason     string
}

// Path 常量：数据目录下的文件名。
const (
	ImageIndexFile  = "index.json"
	TextIndexFile   = "text-index.json"
	DescriptionFile = "descriptions.json"
)

// EmptyIndex 返回一份空图片索引文档。
func EmptyIndex() IndexDoc {
	return IndexDoc{
		Schema:  IndexSchema,
		Encoder: IndexEncoder{ID: EncoderID, Dim: VectorDim, Config: EncoderConfigV1()},
		Entries: []IndexEntry{},
	}
}

// EmptyTextIndex 返回一份空文本索引文档。
func EmptyTextIndex() TextIndexDoc {
	return TextIndexDoc{
		Schema:  IndexSchema,
		Encoder: TextEncoderMeta{ID: TextEncoderID, Dim: TextDim, Config: TextEncoderConfigV1()},
		Entries: []TextIndexEntry{},
	}
}

/* ------------------------------------------------------------------ 路径 */

// ImageIndexPath 返回图片索引文件的绝对路径。
func ImageIndexPath(dataDir string) string { return filepath.Join(dataDir, ImageIndexFile) }

// TextIndexPath 返回文本索引文件的绝对路径。
func TextIndexPath(dataDir string) string { return filepath.Join(dataDir, TextIndexFile) }

// DescriptionPath 返回描述文件的绝对路径。
func DescriptionPath(dataDir string) string { return filepath.Join(dataDir, DescriptionFile) }

/* ------------------------------------------------------------------ 读写 */

// WriteJSONAtomic 先写临时文件再改名，避免进程中断留下半截 JSON。
func WriteJSONAtomic(path string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, payload, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

// LoadImageIndex 读取图片索引并校验兼容性。
//
// 不存在、解析失败、schema / 编码器指纹 / entries 任一不符都返回 compatible=false，
// 由调用方提示重建；这与前端 core.js 的判定保持一致。
func LoadImageIndex(path string) (IndexDoc, LoadInfo) {
	payload, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return IndexDoc{}, LoadInfo{Reason: "missing"}
		}
		return IndexDoc{}, LoadInfo{Reason: "索引文件读取失败：" + err.Error()}
	}

	var doc IndexDoc
	if err := json.Unmarshal(payload, &doc); err != nil {
		return IndexDoc{}, LoadInfo{Exists: true, Reason: "索引文件解析失败：" + err.Error()}
	}

	if doc.Schema != IndexSchema {
		return doc, LoadInfo{
			Exists: true,
			Reason: "schema 不匹配（" + itoa(doc.Schema) + " ≠ " + itoa(IndexSchema) + "）",
		}
	}
	if doc.Encoder.ID != EncoderID || doc.Encoder.Dim != VectorDim {
		return doc, LoadInfo{
			Exists: true,
			Reason: "编码器不匹配（需要 " + EncoderID + "/" + itoa(VectorDim) + " 维）",
		}
	}
	if doc.Entries == nil {
		return doc, LoadInfo{Exists: true, Reason: "索引缺少 entries"}
	}
	return doc, LoadInfo{Exists: true, Compatible: true}
}

// LoadTextIndex 读取文本索引并校验兼容性。
func LoadTextIndex(path string) (TextIndexDoc, LoadInfo) {
	payload, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return TextIndexDoc{}, LoadInfo{Reason: "missing"}
		}
		return TextIndexDoc{}, LoadInfo{Reason: "文本索引读取失败：" + err.Error()}
	}

	var doc TextIndexDoc
	if err := json.Unmarshal(payload, &doc); err != nil {
		return TextIndexDoc{}, LoadInfo{Exists: true, Reason: "文本索引解析失败：" + err.Error()}
	}

	if doc.Schema != IndexSchema {
		return doc, LoadInfo{
			Exists: true,
			Reason: "文本索引 schema 不匹配（" + itoa(doc.Schema) + " ≠ " + itoa(IndexSchema) + "）",
		}
	}
	if doc.Encoder.ID != TextEncoderID || doc.Encoder.Dim != TextDim {
		return doc, LoadInfo{
			Exists: true,
			Reason: "文本编码器不匹配（需要 " + TextEncoderID + "/" + itoa(TextDim) + " 维）",
		}
	}
	if doc.Entries == nil {
		return doc, LoadInfo{Exists: true, Reason: "文本索引缺少 entries"}
	}
	return doc, LoadInfo{Exists: true, Compatible: true}
}

// LoadDescriptions 读取描述文档；文件不存在时返回空文档而不是错误。
func LoadDescriptions(path string) DescriptionDoc {
	doc := DescriptionDoc{Schema: IndexSchema, Entries: map[string]DescriptionEntry{}}
	payload, err := os.ReadFile(path)
	if err != nil {
		return doc
	}
	var parsed DescriptionDoc
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return doc
	}
	if parsed.Entries != nil {
		doc.Entries = parsed.Entries
	}
	return doc
}

// WriteDescriptions 落盘描述文档。
func WriteDescriptions(path string, doc DescriptionDoc) error {
	if doc.Entries == nil {
		doc.Entries = map[string]DescriptionEntry{}
	}
	doc.Schema = IndexSchema
	return WriteJSONAtomic(path, doc)
}

/* ------------------------------------------------------------------ 工具 */

// StripPath 只保留输入的最后一段，防止客户端传路径。
func StripPath(input string) string {
	trimmed := strings.ReplaceAll(input, "\\", "/")
	if index := strings.LastIndex(trimmed, "/"); index >= 0 {
		trimmed = trimmed[index+1:]
	}
	return trimmed
}
