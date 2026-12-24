package store

import (
	"encoding/binary"
	"math/bits"

	"pagezero/internal/model"
)

const (
	opWork byte = 1 + iota
	opEdition
	opUser
	opBook
	opRead
	opLog
	recCounts

	maxPayload = 16 << 20
)

var byteOrder = binary.LittleEndian

type counts [6]uint32

type codec struct {
	dst      []byte
	src      []byte
	decoding bool
	bad      bool
}

func encode(dst []byte, record any) []byte {
	c := codec{dst: dst}
	c.record(record)
	return c.dst
}

func (c *codec) record(record any) {
	switch v := record.(type) {
	case *model.Work:
		c.work(v)
	case *model.Edition:
		c.edition(v)
	case *model.User:
		c.user(v)
	case *model.UserBook:
		c.book(v)
	case *model.ReadThrough:
		c.read(v)
	case *model.ProgressLog:
		c.log(v)
	case *counts:
		c.counts(v)
	}
}

// The argument position is the persisted tag (starting at 1). Append new
// fields at the end and reserve removed positions with nil.
func (c *codec) work(v *model.Work) {
	c.fields(&v.ID, &v.Key, &v.Title, &v.Authors, &v.Year, (*uint64)(&v.Moods), (*uint8)(&v.Pace))
}

func (c *codec) edition(v *model.Edition) {
	c.fields(&v.ID, &v.WorkID, (*uint8)(&v.Format), &v.ISBN13, &v.PageCount, &v.AudioSeconds)
}

func (c *codec) user(v *model.User) {
	c.fields(&v.ID, &v.Key, &v.Handle)
}

func (c *codec) book(v *model.UserBook) {
	c.fields(&v.ID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Status), (*uint8)(&v.Rating),
		&v.MoodsOverridden, (*uint64)(&v.MoodOverrides), &v.PaceOverridden, (*uint8)(&v.PaceOverride),
		&v.AddedAt, &v.UpdatedAt)
}

func (c *codec) read(v *model.ReadThrough) {
	c.fields(&v.ID, &v.UserBookID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Outcome),
		(*int32)(&v.StartedDate), (*int32)(&v.EndedDate))
}

func (c *codec) log(v *model.ProgressLog) {
	c.fields(&v.ID, &v.ReadThroughID, &v.LoggedAt, (*uint8)(&v.Unit), &v.Value)
}

func (c *codec) counts(v *counts) {
	c.fields(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5])
}

func (c *codec) fields(fields ...any) {
	if c.decoding {
		for len(c.src) != 0 && !c.bad {
			tag := int(c.src[0])
			value, rest, ok := lengthValue(c.src[1:])
			if !ok || tag == 0 {
				c.bad = true
				return
			}
			c.src = rest
			if tag <= len(fields) {
				c.decodeField(fields[tag-1], value)
			}
		}
		return
	}
	for i, field := range fields {
		c.encodeField(byte(i+1), field)
	}
}

func lengthValue(src []byte) (value, rest []byte, ok bool) {
	size, n := binary.Uvarint(src)
	if n <= 0 || size > uint64(len(src)-n) {
		return nil, nil, false
	}
	end := n + int(size)
	return src[n:end], src[end:], true
}

func (c *codec) tag(tag byte, size int) {
	c.dst = binary.AppendUvarint(append(c.dst, tag), uint64(size))
}

func (c *codec) encodeField(tag byte, field any) {
	var num [binary.MaxVarintLen64]byte
	var n int
	switch v := field.(type) {
	case *string:
		if *v != "" {
			c.tag(tag, len(*v))
			c.dst = append(c.dst, *v...)
		}
	case *[]string:
		if *v != nil {
			size := 0
			for _, s := range *v {
				size += len(s) + max(1, (bits.Len64(uint64(len(s)))+6)/7)
			}
			c.tag(tag, size)
			for _, s := range *v {
				c.dst = binary.AppendUvarint(c.dst, uint64(len(s)))
				c.dst = append(c.dst, s...)
			}
		}
	case *bool:
		if *v {
			c.dst = append(c.dst, tag, 1, 1)
		}
	case *int64:
		n = binary.PutVarint(num[:], *v)
	case *int32:
		n = binary.PutVarint(num[:], int64(*v))
	case *uint64:
		n = binary.PutUvarint(num[:], *v)
	case *uint32:
		n = binary.PutUvarint(num[:], uint64(*v))
	case *uint16:
		n = binary.PutUvarint(num[:], uint64(*v))
	case *uint8:
		n = binary.PutUvarint(num[:], uint64(*v))
	}
	if n > 1 || (n == 1 && num[0] != 0) {
		c.dst = append(c.dst, tag, byte(n))
		c.dst = append(c.dst, num[:n]...)
	}
}

func (c *codec) decodeField(field any, value []byte) {
	switch v := field.(type) {
	case nil:
	case *string:
		*v = string(value)
	case *[]string:
		*v = []string{}
		for len(value) != 0 {
			part, rest, ok := lengthValue(value)
			if !ok {
				c.bad = true
				return
			}
			*v = append(*v, string(part))
			value = rest
		}
	case *bool:
		if len(value) != 1 || value[0] > 1 {
			c.bad = true
			return
		}
		*v = value[0] != 0
	case *int64:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value)
		*v = num
	case *int32:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value) || int64(int32(num)) != num
		*v = int32(num)
	case *uint64:
		*v = c.unsigned(value, 64)
	case *uint32:
		*v = uint32(c.unsigned(value, 32))
	case *uint16:
		*v = uint16(c.unsigned(value, 16))
	case *uint8:
		*v = uint8(c.unsigned(value, 8))
	}
}

func (c *codec) unsigned(value []byte, width int) uint64 {
	num, n := binary.Uvarint(value)
	c.bad = n <= 0 || n != len(value) || bits.Len64(num) > width
	return num
}

func (s *Store) applyPayload(op byte, payload []byte, snapshot bool) error {
	c := codec{src: payload, decoding: true}
	switch op {
	case opWork:
		var v model.Work
		c.work(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.works))) {
			return ErrCorrupt
		}
		return s.putWork(op, &v, mutation{mode: recovery})
	case opEdition:
		var v model.Edition
		c.edition(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.editions))) {
			return ErrCorrupt
		}
		return s.putEdition(op, &v, mutation{mode: recovery})
	case opUser:
		var v model.User
		c.user(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.users))) {
			return ErrCorrupt
		}
		return s.putUser(op, &v, mutation{mode: recovery})
	case opBook:
		var v model.UserBook
		c.book(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.books))) {
			return ErrCorrupt
		}
		return s.putBook(op, &v, mutation{mode: recovery})
	case opRead:
		var v model.ReadThrough
		c.read(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.reads))) {
			return ErrCorrupt
		}
		return s.putRead(op, &v, mutation{mode: recovery})
	case opLog:
		var v model.ProgressLog
		c.log(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.logs))) {
			return ErrCorrupt
		}
		return s.putLog(&v, mutation{mode: recovery})
	default:
		return ErrCorrupt
	}
}
