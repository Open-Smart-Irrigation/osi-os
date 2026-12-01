package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"math"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	journalZIPLocalSignature      = 0x04034b50
	journalZIPDescriptorSignature = 0x08074b50
	journalZIPCentralSignature    = 0x02014b50
	journalZIPEndSignature        = 0x06054b50
	journalZIPVersion             = 20
	journalZIPDescriptorFlag      = 8
)

var errJournalZIPSize = errors.New("Journal export exceeds the stored ZIP size limit")

type journalZIPMember struct {
	name              string
	offset, size, crc uint32
}

type journalStoredZIP struct {
	write            func(string) error
	offset           uint64
	dosDate, dosTime uint16
	members          []journalZIPMember
}

func newJournalStoredZIP(generated time.Time, write func(string) error) (journalStoredZIP, error) {
	utc := generated.UTC()
	if utc.Year() > 2107 {
		return journalStoredZIP{}, errors.New("Journal export timestamp exceeds the DOS date range")
	}
	return journalStoredZIP{
		write:   write,
		dosDate: uint16((max(1980, utc.Year())-1980)<<9 | int(utc.Month())<<5 | utc.Day()),
		dosTime: uint16(utc.Hour()<<11 | utc.Minute()<<5 | utc.Second()/2),
	}, nil
}

func (z *journalStoredZIP) output(data string) error {
	if err := z.write(data); err != nil {
		return err
	}
	z.offset += uint64(len(data))
	return nil
}

func (z *journalStoredZIP) member(name string, writeData func(func(string) error) error) (jsvalue.Value, error) {
	if len(name) > 255 {
		return jsvalue.Value{}, errors.New("ZIP member name exceeds 255 UTF-8 bytes")
	}
	if z.offset > math.MaxUint32 {
		return jsvalue.Value{}, errJournalZIPSize
	}
	le := binary.LittleEndian
	member := journalZIPMember{name: name, offset: uint32(z.offset)}
	var local [30]byte
	le.PutUint32(local[:], journalZIPLocalSignature)
	le.PutUint16(local[4:], journalZIPVersion)
	le.PutUint16(local[6:], journalZIPDescriptorFlag)
	le.PutUint16(local[10:], z.dosTime)
	le.PutUint16(local[12:], z.dosDate)
	le.PutUint16(local[26:], uint16(len(name)))
	if err := z.output(string(local[:]) + name); err != nil {
		return jsvalue.Value{}, err
	}
	crc, digest := crc32.NewIEEE(), sha256.New()
	err := writeData(func(data string) error {
		if uint64(len(data)) > math.MaxUint32-uint64(member.size) {
			return errJournalZIPSize
		}
		if err := z.output(data); err != nil {
			return err
		}
		chunk := []byte(data)
		crc.Write(chunk)
		digest.Write(chunk)
		member.size += uint32(len(data))
		return nil
	})
	if err != nil {
		return jsvalue.Value{}, err
	}
	member.crc = crc.Sum32()
	var descriptor [16]byte
	le.PutUint32(descriptor[:], journalZIPDescriptorSignature)
	le.PutUint32(descriptor[4:], member.crc)
	le.PutUint32(descriptor[8:], member.size)
	le.PutUint32(descriptor[12:], member.size)
	if err := z.output(string(descriptor[:])); err != nil {
		return jsvalue.Value{}, err
	}
	z.members = append(z.members, member)
	p := jsvalue.Property
	return jsvalue.Obj(
		p("name", jsvalue.Str(name)),
		p("size_bytes", jsvalue.Num(float64(member.size))),
		p("sha256", jsvalue.Str(hex.EncodeToString(digest.Sum(nil)))),
	), nil
}

func (z *journalStoredZIP) finish() error {
	le := binary.LittleEndian
	centralOffset := z.offset
	// Only the directory's start and size are stored in ZIP32. The
	// directory and end record may extend beyond the largest offset.
	if centralOffset > math.MaxUint32 {
		return errJournalZIPSize
	}
	for _, member := range z.members {
		var header [46]byte
		le.PutUint32(header[:], journalZIPCentralSignature)
		le.PutUint16(header[4:], journalZIPVersion)
		le.PutUint16(header[6:], journalZIPVersion)
		le.PutUint16(header[8:], journalZIPDescriptorFlag)
		le.PutUint16(header[12:], z.dosTime)
		le.PutUint16(header[14:], z.dosDate)
		le.PutUint32(header[16:], member.crc)
		le.PutUint32(header[20:], member.size)
		le.PutUint32(header[24:], member.size)
		le.PutUint16(header[28:], uint16(len(member.name)))
		le.PutUint32(header[42:], member.offset)
		if err := z.output(string(header[:]) + member.name); err != nil {
			return err
		}
	}
	var end [22]byte
	le.PutUint32(end[:], journalZIPEndSignature)
	le.PutUint16(end[8:], uint16(len(z.members)))
	le.PutUint16(end[10:], uint16(len(z.members)))
	le.PutUint32(end[12:], uint32(z.offset-centralOffset))
	le.PutUint32(end[16:], uint32(centralOffset))
	return z.output(string(end[:]))
}
