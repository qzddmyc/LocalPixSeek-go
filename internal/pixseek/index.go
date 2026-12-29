package pixseek

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
)

/* ---------------------------------------------------------------- 文档结构 */

// IndexEncoder 是索引里记录的图片编码器指纹。
type IndexEncoder struct {
	ID     string        `json:"id"`
	Dim    int           `json:"dim"`
	Config EncoderConfig `json:"config"`
}

// IndexEntry 是一条图片索引记录，以文件名为主键。
//
// Signature 由 FileSignature 算出：文件名、字节数、写入时间任意一项变化都会让它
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

// IndexMeta 是图片索引的元信息，单独一条记录，用来判断索引是否可用。
//
// 条目不塞进元信息里：几张到几万张图的向量放同一条记录，读一次就要整份反序列化。
type IndexMeta struct {
	Schema  int          `json:"schema"`
	Encoder IndexEncoder `json:"encoder"`
	BuiltAt *string      `json:"builtAt"`
	Count   int          `json:"count"`
}

// TextEncoderMeta 是索引里记录的文本编码器指纹。
type TextEncoderMeta struct {
	ID     string         `json:"id"`
	Dim    int            `json:"dim"`
	Config map[string]any `json:"config"`
}

// TextIndexEntry 是一条文本索引记录。
//
// Norm 是量化前的向量长度，检索时用来算查询覆盖率，所以必须一起存下来。
type TextIndexEntry struct {
	File      string   `json:"file"`
	Vector    string   `json:"vector"`
	Norm      float64  `json:"norm"`
	Terms     []string `json:"terms"`
	Signature string   `json:"signature"`
	UpdatedAt string   `json:"updatedAt"`
}

// TextIndexMeta 是文本索引的元信息，与图片索引各自独立。
type TextIndexMeta struct {
	Schema  int             `json:"schema"`
	Encoder TextEncoderMeta `json:"encoder"`
	BuiltAt *string         `json:"builtAt"`
	Count   int             `json:"count"`
}

// IndexDoc 是一份完整的图片索引（元信息 + 全部条目），供检索与统计一次性取用。
type IndexDoc struct {
	IndexMeta
	Entries []IndexEntry
}

// TextIndexDoc 是一份完整的文本索引。
type TextIndexDoc struct {
	TextIndexMeta
	Entries []TextIndexEntry
}

// DescriptionEntry 是某张图的描述文本。
type DescriptionEntry struct {
	Text      string `json:"text"`
	UpdatedAt string `json:"updatedAt"`
}

// LoadInfo 描述一份索引的加载结论。
//
// Reason 的取值（尤其 "missing"）前端要用来决定提示文案，不能随便改。
type LoadInfo struct {
	Exists     bool
	Compatible bool
	Reason     string
}

/* -------------------------------------------------------------- 索引读取 */

// LoadImageIndex 读取图片索引：先看元信息，再取全部条目。
//
// 元信息不兼容时只带元信息返回，调用方据此提示重建。
func LoadImageIndex(db *DB) (IndexDoc, LoadInfo) {
	doc := IndexDoc{IndexMeta: emptyIndexMeta()}
	var info LoadInfo
	err := db.store.View(func(txn *badger.Txn) error {
		meta, loadInfo := readImageMeta(txn)
		info = loadInfo
		if loadInfo.Exists {
			doc.IndexMeta = meta
		}
		if !loadInfo.Compatible {
			return nil
		}
		doc.Entries = make([]IndexEntry, 0, meta.Count)
		return forEachValue(txn, keyImagePrefix, func(_ string, value []byte) error {
			var entry IndexEntry
			if err := json.Unmarshal(value, &entry); err != nil {
				return err
			}
			doc.Entries = append(doc.Entries, entry)
			return nil
		})
	})
	if err != nil {
		return IndexDoc{IndexMeta: emptyIndexMeta()}, LoadInfo{Exists: true, Reason: "索引读取失败：" + err.Error()}
	}
	return doc, info
}

// LoadTextIndex 读取文本索引并校验兼容性。
func LoadTextIndex(db *DB) (TextIndexDoc, LoadInfo) {
	doc := TextIndexDoc{TextIndexMeta: emptyTextIndexMeta()}
	var info LoadInfo
	err := db.store.View(func(txn *badger.Txn) error {
		meta, loadInfo := readTextMeta(txn)
		info = loadInfo
		if loadInfo.Exists {
			doc.TextIndexMeta = meta
		}
		if !loadInfo.Compatible {
			return nil
		}
		doc.Entries = make([]TextIndexEntry, 0, meta.Count)
		return forEachValue(txn, keyTextPrefix, func(_ string, value []byte) error {
			var entry TextIndexEntry
			if err := json.Unmarshal(value, &entry); err != nil {
				return err
			}
			doc.Entries = append(doc.Entries, entry)
			return nil
		})
	})
	if err != nil {
		return TextIndexDoc{TextIndexMeta: emptyTextIndexMeta()}, LoadInfo{Exists: true, Reason: "文本索引读取失败：" + err.Error()}
	}
	return doc, info
}

// readImageMeta 读图片索引元信息并校验。
//
// schema / 编码器指纹 / 条目数任一不符都返回 compatible=false，由调用方提示重建；
// 这与前端 core.js 的判定保持一致。
func readImageMeta(txn *badger.Txn) (IndexMeta, LoadInfo) {
	var meta IndexMeta
	found, err := getJSON(txn, []byte(keyImageMeta), &meta)
	if !found {
		return meta, LoadInfo{Reason: "missing"}
	}
	if err != nil {
		return meta, LoadInfo{Exists: true, Reason: "索引读取失败：" + err.Error()}
	}
	if meta.Schema != IndexSchema {
		return meta, LoadInfo{
			Exists: true,
			Reason: "schema 不匹配（" + itoa(meta.Schema) + " ≠ " + itoa(IndexSchema) + "）",
		}
	}
	if meta.Encoder.ID != EncoderID || meta.Encoder.Dim != VectorDim {
		return meta, LoadInfo{
			Exists: true,
			Reason: "编码器不匹配（需要 " + EncoderID + "/" + itoa(VectorDim) + " 维）",
		}
	}
	if meta.Count < 0 {
		return meta, LoadInfo{Exists: true, Reason: "索引缺少 entries"}
	}
	return meta, LoadInfo{Exists: true, Compatible: true}
}

// readTextMeta 读文本索引元信息并校验。
func readTextMeta(txn *badger.Txn) (TextIndexMeta, LoadInfo) {
	var meta TextIndexMeta
	found, err := getJSON(txn, []byte(keyTextMeta), &meta)
	if !found {
		return meta, LoadInfo{Reason: "missing"}
	}
	if err != nil {
		return meta, LoadInfo{Exists: true, Reason: "文本索引读取失败：" + err.Error()}
	}
	if meta.Schema != IndexSchema {
		return meta, LoadInfo{
			Exists: true,
			Reason: "文本索引 schema 不匹配（" + itoa(meta.Schema) + " ≠ " + itoa(IndexSchema) + "）",
		}
	}
	if meta.Encoder.ID != TextEncoderID || meta.Encoder.Dim != TextDim {
		return meta, LoadInfo{
			Exists: true,
			Reason: "文本编码器不匹配（需要 " + TextEncoderID + "/" + itoa(TextDim) + " 维）",
		}
	}
	if meta.Count < 0 {
		return meta, LoadInfo{Exists: true, Reason: "文本索引缺少 entries"}
	}
	return meta, LoadInfo{Exists: true, Compatible: true}
}

// LoadDescriptions 读取全部描述，键是文件名。
func LoadDescriptions(db *DB) map[string]DescriptionEntry {
	descriptions := map[string]DescriptionEntry{}
	err := db.store.View(func(txn *badger.Txn) error {
		return forEachValue(txn, keyDescPrefix, func(name string, value []byte) error {
			var entry DescriptionEntry
			if err := json.Unmarshal(value, &entry); err != nil {
				return err
			}
			descriptions[name] = entry
			return nil
		})
	})
	if err != nil {
		return map[string]DescriptionEntry{}
	}
	return descriptions
}

// GetDescription 读一张图的描述；不存在时 found=false。
func GetDescription(db *DB, file string) (DescriptionEntry, bool) {
	var entry DescriptionEntry
	found := false
	_ = db.store.View(func(txn *badger.Txn) error {
		var err error
		found, err = getJSON(txn, descEntryKey(file), &entry)
		// 单条损坏等同于「没有描述」，不影响其它逻辑
		if err != nil {
			found = false
		}
		return nil
	})
	return entry, found
}

// emptyIndexMeta 是空图片索引的元信息。
func emptyIndexMeta() IndexMeta {
	return IndexMeta{
		Schema:  IndexSchema,
		Encoder: IndexEncoder{ID: EncoderID, Dim: VectorDim, Config: EncoderConfigV1()},
	}
}

// emptyTextIndexMeta 是空文本索引的元信息。
func emptyTextIndexMeta() TextIndexMeta {
	return TextIndexMeta{
		Schema:  IndexSchema,
		Encoder: TextEncoderMeta{ID: TextEncoderID, Dim: TextDim, Config: TextEncoderConfigV1()},
	}
}

// syncIndexes 把两份索引整体换成新内容：写入本次结果、摘掉库里不再保留的旧条目，
// 最后更新元信息。
//
// 元信息故意排在最后一批：即使写入中途被打断，界面上也不会出现
// 「count 说有一百条、实际只有七十条」的错位。
func (s *Service) syncIndexes(images []IndexEntry, texts []TextIndexEntry, builtAt, textBuiltAt *string) ([]string, []string, error) {
	var existingImages, existingTexts []string
	err := s.DB.store.View(func(txn *badger.Txn) error {
		var err error
		if existingImages, err = forEachKey(txn, keyImagePrefix); err != nil {
			return err
		}
		existingTexts, err = forEachKey(txn, keyTextPrefix)
		return err
	})
	if err != nil {
		return nil, nil, statusErr(500, "读取现有索引失败：%v", err)
	}

	ops := make([]kv, 0, len(images)+len(texts)+len(existingImages)+len(existingTexts)+2)

	kept := make(map[string]bool, len(images))
	for _, entry := range images {
		kept[entry.File] = true
		payload, err := encodeJSON(entry)
		if err != nil {
			return nil, nil, statusErr(500, "索引条目序列化失败：%v", err)
		}
		ops = append(ops, kv{key: imageEntryKey(entry.File), value: payload})
	}

	keptText := make(map[string]bool, len(texts))
	for _, entry := range texts {
		keptText[entry.File] = true
		payload, err := encodeJSON(entry)
		if err != nil {
			return nil, nil, statusErr(500, "文本索引条目序列化失败：%v", err)
		}
		ops = append(ops, kv{key: textEntryKey(entry.File), value: payload})
	}

	removed := make([]string, 0)
	for _, file := range existingImages {
		if !kept[file] {
			removed = append(removed, file)
			ops = append(ops, kv{key: imageEntryKey(file)})
		}
	}
	removedText := make([]string, 0)
	for _, file := range existingTexts {
		if !keptText[file] {
			removedText = append(removedText, file)
			ops = append(ops, kv{key: textEntryKey(file)})
		}
	}
	sort.Strings(removed)
	sort.Strings(removedText)

	imageMeta := IndexMeta{
		Schema:  IndexSchema,
		Encoder: IndexEncoder{ID: EncoderID, Dim: VectorDim, Config: EncoderConfigV1()},
		BuiltAt: builtAt,
		Count:   len(images),
	}
	textMeta := TextIndexMeta{
		Schema:  IndexSchema,
		Encoder: TextEncoderMeta{ID: TextEncoderID, Dim: TextDim, Config: TextEncoderConfigV1()},
		BuiltAt: textBuiltAt,
		Count:   len(texts),
	}
	imagePayload, err := encodeJSON(imageMeta)
	if err != nil {
		return nil, nil, statusErr(500, "索引元信息序列化失败：%v", err)
	}
	textPayload, err := encodeJSON(textMeta)
	if err != nil {
		return nil, nil, statusErr(500, "文本索引元信息序列化失败：%v", err)
	}
	ops = append(ops,
		kv{key: []byte(keyImageMeta), value: imagePayload},
		kv{key: []byte(keyTextMeta), value: textPayload},
	)

	if err := s.DB.commit(ops); err != nil {
		return nil, nil, statusErr(500, "写入索引失败：%v", err)
	}
	return removed, removedText, nil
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
