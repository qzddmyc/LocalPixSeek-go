package pixseek

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
)

/* ---------------------------------------------------------------- 键布局 */

// 所有数据都放在同一个 Badger 库里，按键前缀分组（纯 ASCII，按字节升序即分组有序）：
//
//	m/state        库级元信息（首次打开时写入）
//	m/image-index  图片索引的元信息（编码器指纹、生成时间）
//	m/text-index   文本索引的元信息
//	b/<file>       图片原始字节
//	bi/<file>      图片的轻量元信息（字节数、写入时间、SHA-1、真实格式）
//	h/<sha1>       内容哈希 → 文件名，用于「同内容不同名只存一份」
//	iv/<file>      一条图片索引记录
//	tv/<file>      一条文本索引记录
//	d/<file>       一条描述记录
//
// 图片字节与它的元信息分成两个键：列库、判重、算签名只需要读 bi/*，不必把几十 MB
// 的图片整个读出来。
const (
	keyState       = "m/state"
	keyImageMeta   = "m/image-index"
	keyTextMeta    = "m/text-index"
	keyBlobPrefix  = "b/"
	keyInfoPrefix  = "bi/"
	keyHashPrefix  = "h/"
	keyImagePrefix = "iv/"
	keyTextPrefix  = "tv/"
	keyDescPrefix  = "d/"

	// ImageIndexLocation / TextIndexLocation 是界面上展示的索引位置：Badger 的键前缀。
	ImageIndexLocation = "iv/*"
	TextIndexLocation  = "tv/*"

	// valueThreshold 是小值与大值的分界：小于它的值直接进 LSM，图片字节走 value log。
	valueThreshold = 1 << 20

	// memTableSize 决定 WAL（.mem 文件）与单事务上限。Badger 打开时按 2 倍长度
	// 预先占位，Windows 上是真实占用磁盘：默认 64MB 会先吃掉 128MB。这里取 32MB，
	// 单事务上限随之变成它的 15%（约 4.8MB），下面 maxCommitBytes 必须留在其下。
	memTableSize = 32 << 20

	// valueLogFileSize 是单个 value log 文件的上限，同样按 2 倍长度占位。默认 1GB
	// 会让空库就占掉 2GB；64MB 约 128MB 占位，仍大于单张图上限（30MB）的两倍。
	valueLogFileSize = 64 << 20

	// blockCacheSize 是读缓存。默认 256MB 是给服务端用的，本地单机图库
	// 32MB 就够把索引块和图片字节的热点缓存住。
	blockCacheSize = 32 << 20

	// gcInterval 是 value log 的回收检查间隔：图片删改多了之后旧字节仍占着磁盘。
	gcInterval = 5 * time.Minute

	// maxCommitBytes / maxCommitOps 把大批写入切成多个事务。Badger 单事务有上限
	// （MemTableSize 的 15%，这里是 4.8MB），一次塞进上万条索引会直接报 ErrTxnTooBig。
	// 3MB 给它留出键与元信息的余量；单条超大值（图片字节）在 Badger 里只算指针大小，
	// 不受这条限制。
	maxCommitBytes = 3 << 20
	maxCommitOps   = 2000
)

func blobKey(file string) []byte       { return []byte(keyBlobPrefix + file) }
func blobInfoKey(file string) []byte   { return []byte(keyInfoPrefix + file) }
func hashKey(hash string) []byte       { return []byte(keyHashPrefix + hash) }
func imageEntryKey(file string) []byte { return []byte(keyImagePrefix + file) }
func textEntryKey(file string) []byte  { return []byte(keyTextPrefix + file) }
func descEntryKey(file string) []byte  { return []byte(keyDescPrefix + file) }

/* ------------------------------------------------------------------- 库 */

// dbState 是库级元信息，相当于「这个目录已经初始化过」的标记。
type dbState struct {
	Schema    int    `json:"schema"`
	CreatedAt string `json:"createdAt"`
}

// DB 包装一个 Badger 库：图片字节、图片索引、文本索引、描述都只存在这里。
//
// 图库就是这个目录本身 —— 备份或迁移整个图库就是拷贝 Dir 这一个目录。
type DB struct {
	// Dir 是库目录的绝对路径；DisplayDir 是界面展示用的路径，通常相对工作目录。
	Dir        string
	DisplayDir string

	store *badger.DB
	stop  chan struct{}
	wg    sync.WaitGroup
}

// displayDir 把库目录换成适合展示的写法：位于工作目录之内就用相对路径
// （如 data/badger），落到别的盘符或工作目录之外才退回绝对路径。
func displayDir(absolute string) string {
	wd, err := os.Getwd()
	if err != nil {
		return absolute
	}
	rel, err := filepath.Rel(wd, absolute)
	if err != nil || strings.HasPrefix(rel, "..") {
		return absolute
	}
	return rel
}

// OpenDatabase 打开（必要时创建）库目录。
//
// 同一个目录同一时刻只能被一个进程打开，第二个实例会在打开时失败，由这里翻译成
// 一句能看懂的话，而不是抛出 Badger 的英文报错。
func OpenDatabase(dir string) (*DB, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, statusErr(500, "无法解析存储目录 %s：%v", dir, err)
	}
	if err := os.MkdirAll(absolute, 0o755); err != nil {
		return nil, statusErr(500, "无法创建存储目录 %s：%v", absolute, err)
	}

	// ValueThreshold 显式写死：小值走 LSM，30MB 的图片自动溢出到 value log，
	// 与「整张图读进内存再编码」的开销相当，但少了文件系统那一层。
	options := badger.DefaultOptions(absolute).
		WithLogger(nil).
		WithValueThreshold(valueThreshold).
		WithValueLogFileSize(valueLogFileSize).
		WithMemTableSize(memTableSize).
		WithBlockCacheSize(blockCacheSize)

	store, err := badger.Open(options)
	if err != nil {
		if strings.Contains(err.Error(), "Another process is using this Badger database") {
			return nil, statusErr(500, "存储目录 %s 已被另一个实例占用，请先关掉那个实例", absolute)
		}
		return nil, statusErr(500, "无法打开存储 %s：%v", absolute, err)
	}

	instance := &DB{Dir: absolute, DisplayDir: displayDir(absolute), store: store, stop: make(chan struct{})}
	if err := instance.initState(); err != nil {
		_ = store.Close()
		return nil, err
	}
	instance.wg.Add(1)
	go instance.gcLoop()
	return instance, nil
}

// Close 先停掉后台回收再关库；已提交的写入不需要额外刷盘。
func (d *DB) Close() error {
	if d == nil || d.store == nil {
		return nil
	}
	close(d.stop)
	d.wg.Wait()
	return d.store.Close()
}

// initState 首次打开时写入库级元信息。
func (d *DB) initState() error {
	err := d.store.Update(func(txn *badger.Txn) error {
		_, err := txn.Get([]byte(keyState))
		if err == nil {
			return nil
		}
		if !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		payload, err := json.Marshal(dbState{Schema: IndexSchema, CreatedAt: nowISO()})
		if err != nil {
			return err
		}
		return txn.Set([]byte(keyState), payload)
	})
	if err != nil {
		return statusErr(500, "初始化存储失败：%v", err)
	}
	return nil
}

// gcLoop 定期回收 value log：删掉的图片字节不回收就一直占着磁盘。
//
// RunValueLogGC 一次只重写一个文件，所以反复调用直到没有可回收的文件为止。
func (d *DB) gcLoop() {
	defer d.wg.Done()
	ticker := time.NewTicker(gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
			for d.store.RunValueLogGC(0.5) == nil {
			}
		}
	}
}

/* --------------------------------------------------------------- 读写糖 */

// kv 是一条待写入的操作；value 为 nil 表示删除。
type kv struct {
	key   []byte
	value []byte
}

// encodeJSON 序列化一条记录的值。
func encodeJSON(value any) ([]byte, error) {
	return json.Marshal(value)
}

// getJSON 读一条 JSON 记录；不存在时返回 false。
func getJSON(txn *badger.Txn, key []byte, target any) (bool, error) {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	value, err := item.ValueCopy(nil)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(value, target); err != nil {
		return true, err
	}
	return true, nil
}

// putJSON 序列化后写一条记录。
func putJSON(txn *badger.Txn, key []byte, value any) error {
	payload, err := encodeJSON(value)
	if err != nil {
		return err
	}
	return txn.Set(key, payload)
}

// forEachValue 按前缀遍历并读值；回调里的值已拷贝，可以安全地带出事务。
func forEachValue(txn *badger.Txn, prefix string, fn func(name string, value []byte) error) error {
	options := badger.DefaultIteratorOptions
	options.Prefix = []byte(prefix)
	options.PrefetchValues = true
	options.PrefetchSize = 32

	iterator := txn.NewIterator(options)
	defer iterator.Close()
	for iterator.Seek([]byte(prefix)); iterator.ValidForPrefix([]byte(prefix)); iterator.Next() {
		item := iterator.Item()
		value, err := item.ValueCopy(nil)
		if err != nil {
			return err
		}
		if err := fn(strings.TrimPrefix(string(item.Key()), prefix), value); err != nil {
			return err
		}
	}
	return nil
}

// forEachKey 按前缀遍历键名（不读值），用于清理不再保留的旧记录。
func forEachKey(txn *badger.Txn, prefix string) ([]string, error) {
	options := badger.DefaultIteratorOptions
	options.Prefix = []byte(prefix)
	options.PrefetchValues = false

	names := make([]string, 0)
	iterator := txn.NewIterator(options)
	defer iterator.Close()
	for iterator.Seek([]byte(prefix)); iterator.ValidForPrefix([]byte(prefix)); iterator.Next() {
		names = append(names, strings.TrimPrefix(string(iterator.Item().Key()), prefix))
	}
	return names, nil
}

// commit 分批提交写入，避免单事务超过 Badger 的批次上限。
func (d *DB) commit(ops []kv) error {
	for start := 0; start < len(ops); {
		end, bytes := start, 0
		for end < len(ops) {
			size := len(ops[end].key) + len(ops[end].value)
			if end > start && (bytes+size > maxCommitBytes || end-start >= maxCommitOps) {
				break
			}
			bytes += size
			end++
		}

		batch := ops[start:end]
		err := d.store.Update(func(txn *badger.Txn) error {
			for _, op := range batch {
				if op.value == nil {
					if err := txn.Delete(op.key); err != nil {
						return err
					}
					continue
				}
				if err := txn.Set(op.key, op.value); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		start = end
	}
	return nil
}
