package s3cmd

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"os"
	"slices"
)

// hashCache remembers MD5 sums of local files between runs. The file format
// is the Python pickle written by upstream s3cmd, so cache files can be
// shared between both programs.
type hashCache struct {
	inodes map[cacheKey]*cacheEntry
}

type cacheKey struct {
	dev, inode uint64
	mtime      int64
}

type cacheEntry struct {
	md5   string
	size  int64
	purge bool
}

func newHashCache() *hashCache { return &hashCache{map[cacheKey]*cacheEntry{}} }

func (c *hashCache) add(dev, inode uint64, mtime, size int64, md5 string) {
	if dev != 0 && inode != 0 {
		c.inodes[cacheKey{dev, inode, mtime}] = &cacheEntry{md5: md5, size: size}
	}
}

func (c *hashCache) md5(dev, inode uint64, mtime, size int64) string {
	if e := c.inodes[cacheKey{dev, inode, mtime}]; e != nil && e.size == size {
		return e.md5
	}
	return ""
}

func (c *hashCache) markAllForPurge() {
	for _, e := range c.inodes {
		e.purge = true
	}
}

func (c *hashCache) unmarkForPurge(dev, inode uint64, mtime, size int64) {
	if e := c.inodes[cacheKey{dev, inode, mtime}]; e != nil && e.size == size {
		e.purge = false
	}
}

func (c *hashCache) purge() {
	for k, e := range c.inodes {
		if e.purge {
			delete(c.inodes, k)
		}
	}
}

func (c *hashCache) save(file string) error {
	tree := map[uint64]map[uint64]map[int64]*cacheEntry{}
	for k, e := range c.inodes {
		if tree[k.dev] == nil {
			tree[k.dev] = map[uint64]map[int64]*cacheEntry{}
		}
		if tree[k.dev][k.inode] == nil {
			tree[k.dev][k.inode] = map[int64]*cacheEntry{}
		}
		tree[k.dev][k.inode][k.mtime] = e
	}
	var b bytes.Buffer
	str := func(s string) {
		b.WriteByte('X')                                               // BINUNICODE
		b.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(s)))) //nolint:gosec // short strings only
		b.WriteString(s)
	}
	num := func(v *big.Int) {
		le := v.Bytes() // big endian magnitude
		if v.Sign() < 0 {
			// two's complement
			m := new(big.Int).Lsh(big.NewInt(1), uint(8*(len(le)+1)))
			le = m.Add(m, v).Bytes()
		} else {
			le = append([]byte{0}, le...)
		}
		b.WriteByte(0x8a)          // LONG1
		b.WriteByte(byte(len(le))) //nolint:gosec // at most 9 bytes
		for _, l := range slices.Backward(le) {
			b.WriteByte(l)
		}
	}
	i64 := func(v int64) { num(big.NewInt(v)) }
	u64 := func(v uint64) { num(new(big.Int).SetUint64(v)) }

	b.WriteString("\x80\x02}(") // PROTO 2, dict, mark
	str("inodes")
	b.WriteString("}(")
	for dev, inodes := range tree {
		u64(dev)
		b.WriteString("}(")
		for ino, mtimes := range inodes {
			u64(ino)
			b.WriteString("}(")
			for mt, e := range mtimes {
				i64(mt)
				b.WriteString("}(")
				str("md5")
				str(e.md5)
				str("size")
				i64(e.size)
				b.WriteByte('u') // SETITEMS
			}
			b.WriteByte('u')
		}
		b.WriteByte('u')
	}
	b.WriteByte('u')
	str("version")
	i64(1)
	b.WriteString("u.")
	//nolint:gosec // nothing confidential in it, the umask decides
	return os.WriteFile(deunicodise(file), b.Bytes(), 0o666)
}

func (c *hashCache) load(file string) error {
	data, err := readLocal(file)
	if err != nil {
		return err
	}
	v, err := unpickle(data)
	if err != nil {
		return err
	}
	top, ok := v.(map[any]any)
	if !ok || top["version"] != int64(1) {
		return nil
	}
	inodes, _ := top["inodes"].(map[any]any)
	for dev, v1 := range inodes {
		m1, _ := v1.(map[any]any)
		for ino, v2 := range m1 {
			m2, _ := v2.(map[any]any)
			for mt, v3 := range m2 {
				e, _ := v3.(map[any]any)
				md5, ok1 := e["md5"].(string)
				size, ok2 := e["size"].(int64)
				d, ok3 := toU64(dev)
				i, ok4 := toU64(ino)
				m, ok5 := mt.(int64)
				if ok1 && ok2 && ok3 && ok4 && ok5 {
					c.add(d, i, m, size, md5)
				}
			}
		}
	}
	return nil
}

func toU64(v any) (uint64, bool) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		return n, true
	}
	return 0, false
}
