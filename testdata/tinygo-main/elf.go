package main

import "encoding/binary"

// The ELF image appendELF writes: a Cortex-M program as an RP2040 links it,
// with code in flash after the 256-byte boot stage, and .data run from RAM but
// loaded from flash right after .text.
const (
	textAddr = 0x10000100
	textSize = 0x40
	dataAddr = 0x20000000
	dataSize = 8
	dataLMA  = textAddr + textSize
	bssAddr  = dataAddr + dataSize
	bssSize  = 0x20
	entry    = textAddr | 1 // Bit 0 marks Thumb code.

	textOff = 0x80
	dataOff = textOff + textSize
	symOff  = dataOff + dataSize
)

// Section indices, in the order the section headers are written.
const (
	secNull = iota
	secText
	secData
	secBSS
	secSymtab
	secStrtab
	secShstrtab
	numSections
)

// Symbol types, as ELF numbers them.
const (
	sttNoType = 0
	sttObject = 1
	sttFunc   = 2
)

// elfSymbol is a symbol table entry appendELF writes.
type elfSymbol struct {
	name       string
	value      uint32
	size       uint32
	global     bool
	typ        byte
	section    uint16
	addr       uint64 // Where the symbol's first byte is: value with the Thumb bit clear.
	sectionStr string
	skipped    bool // Not one a report lists.
}

// symbols are written in this order, locals first as ELF requires.
var symbols = [...]elfSymbol{
	// An ARM mapping symbol: Thumb code starts here. A label, not a symbol
	// of the program.
	{name: "$t", value: textAddr, typ: sttNoType, section: secText, skipped: true},
	{name: "buf", value: bssAddr, size: bssSize, typ: sttObject, section: secBSS, addr: bssAddr, sectionStr: ".bss"},
	{name: "reset_handler", value: entry, size: 0x10, global: true, typ: sttFunc, section: secText, addr: textAddr, sectionStr: ".text"},
	{name: "counter", value: dataAddr, size: 4, global: true, typ: sttObject, section: secData, addr: dataAddr, sectionStr: ".data"},
	// A boundary a linker script defines.
	{name: "_sbss", value: bssAddr, global: true, typ: sttNoType, section: secBSS, addr: bssAddr, sectionStr: ".bss"},
}

const firstGlobal = 2 // Index of the first global in symbols.

// appendELF appends a little-endian ELF32 executable for ARM to dst: two
// PT_LOAD segments, .text, .data and .bss, and a symbol table naming symbols.
func appendELF(dst []byte) []byte {
	le := binary.LittleEndian
	start := len(dst)
	var strtab, shstrtab []byte
	strtab = append(strtab, 0)
	var nameOff [len(symbols)]uint32
	for i, s := range symbols {
		nameOff[i] = uint32(len(strtab))
		strtab = append(append(strtab, s.name...), 0)
	}
	var secName [numSections]uint32
	shstrtab = append(shstrtab, 0)
	for i, n := range [numSections]string{"", ".text", ".data", ".bss", ".symtab", ".strtab", ".shstrtab"} {
		if n != "" {
			secName[i] = uint32(len(shstrtab))
			shstrtab = append(append(shstrtab, n...), 0)
		}
	}
	strOff := uint32(symOff + 16*(1+len(symbols)))
	shstrOff := strOff + uint32(len(strtab))
	shOff := (shstrOff + uint32(len(shstrtab)) + 3) &^ 3

	// ELF header.
	dst = append(dst, 0x7f, 'E', 'L', 'F', 1 /*32-bit*/, 1 /*little endian*/, 1 /*version*/)
	dst = append(dst, make([]byte, 9)...)
	dst = le.AppendUint16(dst, 2)  // ET_EXEC
	dst = le.AppendUint16(dst, 40) // EM_ARM
	dst = le.AppendUint32(dst, 1)
	dst = le.AppendUint32(dst, entry)
	dst = le.AppendUint32(dst, 52) // Program headers follow the ELF header.
	dst = le.AppendUint32(dst, shOff)
	dst = le.AppendUint32(dst, 0x05000200) // EABI version 5, soft float.
	dst = le.AppendUint16(dst, 52)
	dst = le.AppendUint16(dst, 32)
	dst = le.AppendUint16(dst, 2)
	dst = le.AppendUint16(dst, 40)
	dst = le.AppendUint16(dst, numSections)
	dst = le.AppendUint16(dst, secShstrtab)

	phdr := func(off, vaddr, paddr, filesz, memsz, flags uint32) {
		dst = le.AppendUint32(dst, 1) // PT_LOAD
		for _, v := range [...]uint32{off, vaddr, paddr, filesz, memsz, flags, 4} {
			dst = le.AppendUint32(dst, v)
		}
	}
	phdr(textOff, textAddr, textAddr, textSize, textSize, 5 /*R+X*/)
	phdr(dataOff, dataAddr, dataLMA, dataSize, dataSize+bssSize, 6 /*R+W*/)

	pad := func(off uint32) {
		for uint32(len(dst)-start) < off {
			dst = append(dst, 0)
		}
	}
	pad(textOff)
	for i := range textSize / 2 {
		dst = le.AppendUint16(dst, 0xbf00|uint16(i&0xff)) // Thumb hints: it is never run.
	}
	dst = le.AppendUint32(dst, 0xdeadbeef)
	dst = le.AppendUint32(dst, 0)

	dst = append(dst, make([]byte, 16)...) // Symbol 0 is null.
	for i, s := range symbols {
		info := s.typ
		if s.global {
			info |= 1 << 4 // STB_GLOBAL
		}
		dst = le.AppendUint32(dst, nameOff[i])
		dst = le.AppendUint32(dst, s.value)
		dst = le.AppendUint32(dst, s.size)
		dst = append(dst, info, 0)
		dst = le.AppendUint16(dst, s.section)
	}
	dst = append(dst, strtab...)
	dst = append(dst, shstrtab...)
	pad(shOff)

	shdr := func(name, typ, flags, addr, off, size, link, info, align, entsize uint32) {
		for _, v := range [...]uint32{name, typ, flags, addr, off, size, link, info, align, entsize} {
			dst = le.AppendUint32(dst, v)
		}
	}
	const (
		write, alloc, exec = 1, 2, 4
		progbits, symtab   = 1, 2
		strtabType, nobits = 3, 8
	)
	shdr(0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	shdr(secName[secText], progbits, alloc|exec, textAddr, textOff, textSize, 0, 0, 4, 0)
	shdr(secName[secData], progbits, write|alloc, dataAddr, dataOff, dataSize, 0, 0, 4, 0)
	shdr(secName[secBSS], nobits, write|alloc, bssAddr, symOff, bssSize, 0, 0, 4, 0)
	shdr(secName[secSymtab], symtab, 0, 0, symOff, 16*(1+uint32(len(symbols))), secStrtab, 1+firstGlobal, 4, 16)
	shdr(secName[secStrtab], strtabType, 0, 0, strOff, uint32(len(strtab)), 0, 0, 1, 0)
	shdr(secName[secShstrtab], strtabType, 0, 0, shstrOff, uint32(len(shstrtab)), 0, 0, 1, 0)
	return dst
}
