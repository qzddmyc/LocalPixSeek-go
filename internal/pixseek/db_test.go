package pixseek

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func testDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenDatabase(t.TempDir())
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// noisePNG 生成一张压不小的 PNG：用可重现的伪随机像素填满画布，
// 好让编码后的字节数确定地跨过 valueThreshold。
func noisePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	seed := uint32(0x9e3779b9)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			seed ^= seed << 13
			seed ^= seed >> 17
			seed ^= seed << 5
			canvas.SetRGBA(x, y, color.RGBA{R: uint8(seed), G: uint8(seed >> 8), B: uint8(seed >> 16), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		t.Fatalf("编码 PNG 失败：%v", err)
	}
	return buf.Bytes()
}

// update 在一个写事务里跑 fn，供测试直接摆布存储内容。
func update(t *testing.T, db *DB, fn func(txn *badger.Txn) error) {
	t.Helper()
	if err := db.store.Update(fn); err != nil {
		t.Fatalf("写事务失败：%v", err)
	}
}

// 图片字节超过 valueThreshold 后会落到 value log，读回必须逐字节一致。
func TestLargeImageRoundTripThroughValueLog(t *testing.T) {
	data := noisePNG(t, 768, 768)
	if len(data) <= valueThreshold {
		t.Fatalf("测试图只有 %d 字节，没有跨过 valueThreshold（%d）", len(data), valueThreshold)
	}

	db := testDB(t)
	saved, err := SaveLibraryImage(db, data, "large.png")
	if err != nil {
		t.Fatalf("入库失败：%v", err)
	}
	if saved.Bytes != int64(len(data)) {
		t.Fatalf("记录字节数 = %d，期望 %d", saved.Bytes, len(data))
	}

	got, _, found := ReadImageBytes(db, saved.File)
	if !found {
		t.Fatal("刚入库的图片读不到")
	}
	if !bytes.Equal(got, data) {
		t.Fatal("读回的字节和原始图片不一致")
	}
}

// 同内容不同名字应该复用已有记录，图库里只留一份字节。
func TestSaveLibraryImageReusesSameContent(t *testing.T) {
	data := encodePNG(t, 48, 48, color.RGBA{R: 10, G: 120, B: 200, A: 255})
	db := testDB(t)

	first, err := SaveLibraryImage(db, data, "first.png")
	if err != nil {
		t.Fatalf("首次入库失败：%v", err)
	}
	second, err := SaveLibraryImage(db, data, "second.png")
	if err != nil {
		t.Fatalf("二次入库失败：%v", err)
	}
	if !second.Reused {
		t.Fatal("同内容再次入库应标记为复用")
	}
	if second.File != first.File {
		t.Fatalf("复用时应沿用已有文件名 %q，实际 %q", first.File, second.File)
	}

	if files := ListLibraryFiles(db); len(files) != 1 {
		t.Fatalf("图库里应有 1 张图，实际 %d 张", len(files))
	}
}

// 删除要连图片字节、元信息、索引条目、文本条目、描述一起清掉，并把两份索引的 count 同步下来。
func TestDeleteLibraryImageClearsIndexEntries(t *testing.T) {
	db := testDB(t)
	pixels := encodePNG(t, 32, 32, color.RGBA{R: 200, G: 40, B: 40, A: 255})
	saved, err := SaveLibraryImage(db, pixels, "shot.png")
	if err != nil {
		t.Fatalf("入库失败：%v", err)
	}

	info, err := EncodeImage(pixels)
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}
	builtAt := nowISO()

	update(t, db, func(txn *badger.Txn) error {
		imageMeta := emptyIndexMeta()
		imageMeta.BuiltAt = &builtAt
		imageMeta.Count = 1
		if err := putJSON(txn, []byte(keyImageMeta), imageMeta); err != nil {
			return err
		}
		entry := IndexEntry{
			File:      saved.File,
			Vector:    info.Base64,
			Signature: FileSignature(saved.File, saved.Bytes, nowMillis()),
			Width:     info.Width,
			Height:    info.Height,
			Format:    info.Format,
			AddedAt:   builtAt,
		}
		if err := putJSON(txn, imageEntryKey(saved.File), entry); err != nil {
			return err
		}

		textMeta := emptyTextIndexMeta()
		textMeta.BuiltAt = &builtAt
		textMeta.Count = 1
		if err := putJSON(txn, []byte(keyTextMeta), textMeta); err != nil {
			return err
		}
		text := &Service{DB: db}
		_, _, err := text.setDescription(saved.File, "红色方块")
		if err != nil {
			return err
		}
		textEntry := TextIndexEntry{File: saved.File, Signature: TextSignature("红色方块"), UpdatedAt: builtAt}
		return putJSON(txn, textEntryKey(saved.File), textEntry)
	})

	if _, err := DeleteLibraryImage(db, saved.File); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if files := ListLibraryFiles(db); len(files) != 0 {
		t.Fatalf("删除后图库应清空，实际还有 %d 张", len(files))
	}
	if _, _, found := ReadImageBytes(db, saved.File); found {
		t.Fatal("删除后还能读到图片字节")
	}

	imageIndex, _ := LoadImageIndex(db)
	if imageIndex.Count != 0 || len(imageIndex.Entries) != 0 {
		t.Fatalf("删除后图片索引有 %d 条（count=%d），期望 0 条", len(imageIndex.Entries), imageIndex.Count)
	}
	if imageIndex.BuiltAt != nil {
		t.Fatalf("空索引不该留下生成时间，实际 %q", *imageIndex.BuiltAt)
	}

	textIndex, _ := LoadTextIndex(db)
	if textIndex.Count != 0 || len(textIndex.Entries) != 0 {
		t.Fatalf("删除后文本索引有 %d 条（count=%d），期望 0 条", len(textIndex.Entries), textIndex.Count)
	}
	if descriptions := LoadDescriptions(db); len(descriptions) != 0 {
		t.Fatalf("删除后还剩 %d 条描述，期望 0", len(descriptions))
	}
}

// 哈希索引跟着图片一起删：删掉之后再传同内容，应该重新入库而不是误判为复用。
func TestHashIndexClearedOnDelete(t *testing.T) {
	data := encodePNG(t, 40, 40, color.RGBA{R: 30, G: 90, B: 160, A: 255})
	db := testDB(t)

	first, err := SaveLibraryImage(db, data, "cat.png")
	if err != nil {
		t.Fatalf("首次入库失败：%v", err)
	}
	if _, err := DeleteLibraryImage(db, first.File); err != nil {
		t.Fatalf("删除失败：%v", err)
	}

	again, err := SaveLibraryImage(db, data, "cat.png")
	if err != nil {
		t.Fatalf("重新入库失败：%v", err)
	}
	if again.Reused {
		t.Fatal("图库里已经没有这份内容，不该判为复用")
	}
	if _, _, found := ReadImageBytes(db, again.File); !found {
		t.Fatalf("重新入库后读不到 %q", again.File)
	}
}

// 哈希索引指向的记录不在了（比如手工清过库），不能把这次入库当成复用。
func TestStaleHashPointerIsNotReused(t *testing.T) {
	data := encodePNG(t, 40, 40, color.RGBA{R: 90, G: 30, B: 160, A: 255})
	db := testDB(t)

	update(t, db, func(txn *badger.Txn) error {
		return txn.Set(hashKey(sha1Hex(data)), []byte("gone.png"))
	})

	saved, err := SaveLibraryImage(db, data, "cat.png")
	if err != nil {
		t.Fatalf("入库失败：%v", err)
	}
	if saved.Reused {
		t.Fatal("哈希索引指向的文件不存在，不该判为复用")
	}
	if files := ListLibraryFiles(db); len(files) != 1 {
		t.Fatalf("图库里应有 1 张图，实际 %d 张", len(files))
	}
}

// 重传同一张图但没带描述时，已有描述必须留着；带了新描述就覆盖。
func TestReuploadKeepsDescriptionWhenOmitted(t *testing.T) {
	data := encodePNG(t, 36, 36, color.RGBA{R: 180, G: 60, B: 40, A: 255})
	db := testDB(t)
	service := &Service{DB: db}

	first, err := service.SaveLibraryImage(data, "poster.png", "橙色渐变背景图")
	if err != nil {
		t.Fatalf("首次入库失败：%v", err)
	}
	if first.Description != "橙色渐变背景图" {
		t.Fatalf("首次入库的描述 = %q，期望“橙色渐变背景图”", first.Description)
	}

	// 不带描述重传：复用同一份字节，描述原样保留
	second, err := service.SaveLibraryImage(data, "renamed.png", "")
	if err != nil {
		t.Fatalf("无描述重传失败：%v", err)
	}
	if !second.Reused || second.Name != first.Name {
		t.Fatalf("应复用 %q，实际 reused=%v file=%q", first.Name, second.Reused, second.Name)
	}
	if second.Description != "橙色渐变背景图" {
		t.Fatalf("无描述重传后描述 = %q，不该被清掉", second.Description)
	}

	// 带新描述重传：覆盖旧描述
	third, err := service.SaveLibraryImage(data, "renamed.png", "橙色方块宣传图")
	if err != nil {
		t.Fatalf("带描述重传失败：%v", err)
	}
	if third.Description != "橙色方块宣传图" {
		t.Fatalf("带描述重传后描述 = %q，期望“橙色方块宣传图”", third.Description)
	}
	if entry, found := GetDescription(db, third.Name); !found || entry.Text != "橙色方块宣传图" {
		t.Fatalf("库里的描述 = %+v（found=%v），期望“橙色方块宣传图”", entry, found)
	}
}

// 界面上「存储」要的是 data/badger 这种写法：工作目录之内取相对路径，
// 工作目录之外（如临时目录）仍回退成绝对路径，避免出现一串 ..
func TestDisplayDirPrefersRelativeWithinWorkingDir(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取工作目录失败：%v", err)
	}
	outside := t.TempDir()
	if wd, err = filepath.EvalSymlinks(wd); err != nil {
		t.Fatalf("解析工作目录失败：%v", err)
	}
	if outside, err = filepath.EvalSymlinks(outside); err != nil {
		t.Fatalf("解析临时目录失败：%v", err)
	}

	inside := filepath.Join(wd, "data", "badger")
	if got := displayDir(inside); got != filepath.Join("data", "badger") {
		t.Fatalf("工作目录内的展示路径 = %q，期望 %q", got, filepath.Join("data", "badger"))
	}
	if got := displayDir(outside); got != outside {
		t.Fatalf("工作目录外的展示路径 = %q，期望回退成绝对路径 %q", got, outside)
	}
}

// 描述写进 d/<file>，重新打开库后仍然读得到。
func TestDescriptionSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(dir)
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	service := &Service{DB: db}
	if _, changed, err := service.setDescription("cat.png", "窗台上的橘猫"); err != nil || !changed {
		t.Fatalf("写描述失败：%v（changed=%v）", err, changed)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭存储失败：%v", err)
	}

	reopened, err := OpenDatabase(dir)
	if err != nil {
		t.Fatalf("重新打开存储失败：%v", err)
	}
	defer func() { _ = reopened.Close() }()

	entry, found := GetDescription(reopened, "cat.png")
	if !found || entry.Text != "窗台上的橘猫" {
		t.Fatalf("重开后描述 = %+v（found=%v），期望“窗台上的橘猫”", entry, found)
	}
}
