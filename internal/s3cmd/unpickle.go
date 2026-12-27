package s3cmd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

type pickleMark struct{}

// unpickler understands the subset of the pickle protocol needed for plain
// data: dicts, lists, strings, numbers. Nothing in it can execute code. Its
// methods panic on invalid data.
type unpickler struct {
	data  []byte
	pos   int
	stack []any
	memo  map[int]any
}

func unpickle(p []byte) (res any, err error) {
	defer func() {
		if r := recover(); r != nil { // out of range access on truncated data
			err = fmt.Errorf("invalid pickle data: %v", r)
		}
	}()
	u := &unpickler{data: p, memo: map[int]any{}}
	for {
		op := u.byte()
		if op == '.' {
			return u.pop(), nil
		}
		if !u.structure(op) && !u.number(op) && !u.constant(op) && !u.text(op) && !u.memoize(op) {
			return nil, fmt.Errorf("unsupported pickle opcode 0x%02x", op)
		}
	}
}

func (u *unpickler) take(n int) []byte {
	b := u.data[u.pos : u.pos+n]
	u.pos += n
	return b
}

func (u *unpickler) byte() byte { return u.take(1)[0] }
func (u *unpickler) u32() int   { return int(binary.LittleEndian.Uint32(u.take(4))) }

func (u *unpickler) line() string {
	i := bytes.IndexByte(u.data[u.pos:], '\n')
	return string(bytes.TrimSuffix(u.take(i+1), []byte("\n")))
}

func (u *unpickler) lineInt() int {
	n, err := strconv.Atoi(u.line())
	if err != nil {
		panic(err)
	}
	return n
}

func (u *unpickler) push(v any) { u.stack = append(u.stack, v) }
func (u *unpickler) top() any   { return u.stack[len(u.stack)-1] }
func (u *unpickler) pop() any {
	v := u.top()
	u.stack = u.stack[:len(u.stack)-1]
	return v
}

func (u *unpickler) popMark() []any {
	for i := len(u.stack) - 1; ; i-- {
		if _, ok := u.stack[i].(pickleMark); ok {
			items := slices.Clone(u.stack[i+1:])
			u.stack = u.stack[:i]
			return items
		}
	}
}

// setItems adds alternating keys and values to the dict on top of the stack.
func (u *unpickler) setItems(items []any) {
	m, ok := u.top().(map[any]any)
	if !ok {
		panic("items without a dict")
	}
	for i := 0; i+1 < len(items); i += 2 {
		m[items[i]] = items[i+1]
	}
}

func (u *unpickler) structure(op byte) bool {
	switch op {
	case 0x80: // PROTO
		u.take(1)
	case 0x95: // FRAME
		u.take(8)
	case '(':
		u.push(pickleMark{})
	case '}':
		u.push(map[any]any{})
	case 'd':
		items := u.popMark()
		u.push(map[any]any{})
		u.setItems(items)
	case 's':
		v, k := u.pop(), u.pop()
		u.setItems([]any{k, v})
	case 'u':
		u.setItems(u.popMark())
	default:
		return false
	}
	return true
}

func (u *unpickler) number(op byte) bool {
	switch op {
	case 'K':
		u.push(int64(u.byte()))
	case 'M':
		u.push(int64(binary.LittleEndian.Uint16(u.take(2))))
	case 'J':
		u.push(int64(int32(u.u32()))) //nolint:gosec // the sign bit is meant to be interpreted
	case 0x8a: // LONG1
		u.push(pickleLong(u.take(int(u.byte()))))
	case 'I', 'L':
		u.push(pickleDecimal(u.line()))
	default:
		return false
	}
	return true
}

func (u *unpickler) constant(op byte) bool {
	switch op {
	case 0x88:
		u.push(true)
	case 0x89:
		u.push(false)
	case 'N':
		u.push(nil)
	default:
		return false
	}
	return true
}

func (u *unpickler) text(op byte) bool {
	switch op {
	case 'X', 'T': // BINUNICODE, BINSTRING
		u.push(string(u.take(u.u32())))
	case 0x8c, 'U': // SHORT_BINUNICODE, SHORT_BINSTRING
		u.push(string(u.take(int(u.byte()))))
	case 'S':
		u.push(strings.Trim(u.line(), `'"`))
	case 'V':
		u.push(u.line())
	default:
		return false
	}
	return true
}

func (u *unpickler) memoize(op byte) bool {
	switch op {
	case 0x94: // MEMOIZE
		u.memo[len(u.memo)] = u.top()
	case 'q':
		u.memo[int(u.byte())] = u.top()
	case 'r':
		u.memo[u.u32()] = u.top()
	case 'p':
		u.memo[u.lineInt()] = u.top()
	case 'h':
		u.push(u.memo[int(u.byte())])
	case 'j':
		u.push(u.memo[u.u32()])
	case 'g':
		u.push(u.memo[u.lineInt()])
	default:
		return false
	}
	return true
}

// pickleDecimal parses a number in text form.
func pickleDecimal(s string) any {
	s = strings.TrimSuffix(s, "L")
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		panic(err)
	}
	return n
}

// pickleLong decodes a little endian number in two's complement.
func pickleLong(b []byte) any {
	if len(b) == 0 {
		return int64(0)
	}
	be := slices.Clone(b)
	slices.Reverse(be)
	n := new(big.Int).SetBytes(be)
	if be[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(8*len(b))))
	}
	if n.IsInt64() {
		return n.Int64()
	}
	return n.Uint64()
}
