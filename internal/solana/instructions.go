package solana

import "errors"

// Instruction is one top-level instruction. Accounts index into the tx's static
// keys first, then its lookup tables; the program is always a static key.
type Instruction struct {
	Program  []byte
	Accounts []int
	Data     []byte
}

// Instructions reads everything after the blockhash: the top-level instructions
// and how many address lookup tables the tx uses. It fails unless it accounts
// for every byte, so nothing in the message goes unseen.
func (t *Tx) Instructions() (ins []Instruction, lookups int, err error) {
	raw := t.Raw
	off := t.bhOffset + 32
	short := errors.New("tx: truncated instructions")
	// vec reads a length-prefixed byte array.
	vec := func() ([]byte, bool) {
		n, o, err := readShortVec(raw, off)
		if err != nil || o+n > len(raw) {
			return nil, false
		}
		off = o + n
		return raw[o:off], true
	}
	n, off2, err := readShortVec(raw, off)
	if err != nil {
		return nil, 0, err
	}
	off = off2
	for i := 0; i < n; i++ {
		if off >= len(raw) {
			return nil, 0, short
		}
		p := int(raw[off])
		off++
		if p >= len(t.AccountKeys) {
			return nil, 0, errors.New("tx: program is not a static key")
		}
		accts, ok1 := vec()
		data, ok2 := vec()
		if !ok1 || !ok2 {
			return nil, 0, short
		}
		in := Instruction{Program: t.AccountKeys[p], Data: data}
		for _, a := range accts {
			in.Accounts = append(in.Accounts, int(a))
		}
		ins = append(ins, in)
	}
	if raw[t.msgOffset]&0x80 != 0 {
		if lookups, off, err = readShortVec(raw, off); err != nil {
			return nil, 0, err
		}
		for i := 0; i < lookups; i++ {
			off += 32 // table address
			if off > len(raw) {
				return nil, 0, short
			}
			_, ok1 := vec() // writable indexes
			_, ok2 := vec() // readonly indexes
			if !ok1 || !ok2 {
				return nil, 0, short
			}
		}
	}
	if off != len(raw) {
		return nil, 0, errors.New("tx: unexpected bytes after the message")
	}
	return ins, lookups, nil
}
