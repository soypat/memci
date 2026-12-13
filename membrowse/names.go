package membrowse

import (
	"strconv"

	"github.com/soypat/tinyboot/build/xelf"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

// The portal names ELF enums as readelf and pyelftools do ("EM_ARM", "PT_LOAD"),
// where xelf's stringers produce prose ("ARM", "Loadable segment"). These
// tables give the names it expects for the values firmware binaries use; any
// other value is written as its number, under the same prefix.

var machineNames = [...]struct {
	m          xelf.Machine
	name, arch string
}{
	{xelf.MachineARM, "EM_ARM", "ARM"},
	{xelf.MachineAARCH64, "EM_AARCH64", "AArch64"},
	{xelf.MachineRISCV, "EM_RISCV", "RISC-V"},
	{xelf.MachineXtensa, "EM_XTENSA", "Xtensa"},
	{xelf.MachineAVR, "EM_AVR", "AVR"},
	{xelf.MachineMSP430, "EM_MSP430", "MSP430"},
	{xelf.Machine386, "EM_386", "x86"},
	{xelf.MachineX86_64, "EM_X86_64", "x64"},
	{xelf.MachineMIPS, "EM_MIPS", "MIPS"},
	{xelf.MachinePPC, "EM_PPC", "PowerPC"},
	{xelf.MachinePPC64, "EM_PPC64", "PowerPC64"},
	{xelf.MachineSPARC, "EM_SPARC", "SPARC"},
	{xelf.MachineLoongArch, "EM_LOONGARCH", "LoongArch"},
}

// appendMachine appends m's EM_* name.
func appendMachine(dst []byte, m xelf.Machine) []byte {
	for _, e := range machineNames {
		if e.m == m {
			return append(dst, e.name...)
		}
	}
	return strconv.AppendUint(append(dst, "EM_"...), uint64(m), 10)
}

// appendArch appends the name of m's architecture, or m's EM_* name when the
// table does not know it.
func appendArch(dst []byte, m xelf.Machine) []byte {
	for _, e := range machineNames {
		if e.m == m {
			return append(dst, e.arch...)
		}
	}
	return appendMachine(dst, m)
}

// appendFileType appends t's ET_* name.
func appendFileType(dst []byte, t xelf.Type) []byte {
	switch t {
	case xelf.TypeNone:
		return append(dst, "ET_NONE"...)
	case xelf.TypeRelocatable:
		return append(dst, "ET_REL"...)
	case xelf.TypeExecutable:
		return append(dst, "ET_EXEC"...)
	case xelf.TypeDynamic:
		return append(dst, "ET_DYN"...)
	case xelf.TypeCore:
		return append(dst, "ET_CORE"...)
	}
	return strconv.AppendUint(append(dst, "ET_"...), uint64(t), 10)
}

// appendProgType appends t's PT_* name. Processor-specific values are named
// for the machine that defines them.
func appendProgType(dst []byte, t xelf.ProgType, m xelf.Machine) []byte {
	switch t {
	case xelf.ProgTypeNull:
		return append(dst, "PT_NULL"...)
	case xelf.ProgTypeLoad:
		return append(dst, "PT_LOAD"...)
	case xelf.ProgTypeDynamic:
		return append(dst, "PT_DYNAMIC"...)
	case xelf.ProgTypeInterp:
		return append(dst, "PT_INTERP"...)
	case xelf.ProgTypeNote:
		return append(dst, "PT_NOTE"...)
	case xelf.ProgTypeSHLib:
		return append(dst, "PT_SHLIB"...)
	case xelf.ProgTypePHDR:
		return append(dst, "PT_PHDR"...)
	case xelf.ProgTypeTLS:
		return append(dst, "PT_TLS"...)
	case xelf.ProgTypeGNU_EH_Frame:
		return append(dst, "PT_GNU_EH_FRAME"...)
	case xelf.ProgTypeGNU_Stack:
		return append(dst, "PT_GNU_STACK"...)
	case xelf.ProgTypeGNU_RELRO:
		return append(dst, "PT_GNU_RELRO"...)
	case xelf.ProgTypeGNU_Property:
		return append(dst, "PT_GNU_PROPERTY"...)
	case xelf.ProgTypeARM_EXIdx:
		switch m {
		case xelf.MachineARM:
			return append(dst, "PT_ARM_EXIDX"...)
		case xelf.MachineAARCH64:
			return append(dst, "PT_AARCH64_UNWIND"...)
		}
	case xelf.ProgTypeARM_ARCHExt:
		switch m {
		case xelf.MachineARM:
			return append(dst, "PT_ARM_ARCHEXT"...)
		case xelf.MachineAARCH64:
			return append(dst, "PT_AARCH64_ARCHEXT"...)
		}
	}
	dst = append(dst, "PT_0x"...)
	return strconv.AppendUint(dst, uint64(t), 16)
}

// appendProgFlags appends a segment's permissions as readelf prints them, in
// R, W, X order: "RX", "RW". A segment with none is "---".
func appendProgFlags(dst []byte, f xelf.ProgFlag) []byte {
	n := len(dst)
	if f&xelf.ProgFlagR != 0 {
		dst = append(dst, 'R')
	}
	if f&xelf.ProgFlagW != 0 {
		dst = append(dst, 'W')
	}
	if f&xelf.ProgFlagX != 0 {
		dst = append(dst, 'X')
	}
	if len(dst) == n {
		dst = append(dst, "---"...)
	}
	return dst
}

// appendRegionType appends a declared region's attributes as the portal's
// region type: "rx", or "rw!x" with negated ones. A region declared without
// attributes is "UNKNOWN". The letters come in xld's canonical order rather than
// as the script spelled them.
func appendRegionType(dst []byte, r xld.Region) []byte {
	if r.Attr == 0 && r.NotAttr == 0 {
		return append(dst, "UNKNOWN"...)
	}
	dst = r.Attr.AppendString(dst)
	if r.NotAttr != 0 {
		dst = r.NotAttr.AppendString(append(dst, '!'))
	}
	return dst
}

func bindName(b xobj.Bind) string {
	switch b {
	case xobj.BindLocal:
		return "LOCAL"
	case xobj.BindGlobal:
		return "GLOBAL"
	case xobj.BindWeak:
		return "WEAK"
	}
	return "UNKNOWN"
}

func symTypeName(s *xobj.Symbol) string {
	switch {
	case s.Func:
		return "FUNC"
	case s.Untyped:
		return "NOTYPE"
	}
	return "OBJECT"
}
