package membrowse

import (
	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

// AppendAnalysis appends a's memory_analysis object, the analysis a [Report]
// carries. It describes the sections occupying memory, [footprint.Section.Resident],
// and their symbols.
func AppendAnalysis(dst []byte, a *footprint.Analysis) []byte {
	var w jsonx.Writer
	w.Reset(dst)
	writeAnalysis(&w, a)
	return w.B
}

func writeAnalysis(w *jsonx.Writer, a *footprint.Analysis) {
	var buf [64]byte
	isELF := a.Format == xobj.FormatELF
	w.BeginObject()
	w.Key("architecture")
	if isELF {
		w.Bytes(appendArch(buf[:0], a.Machine))
	} else {
		w.String("WebAssembly")
	}
	if a.Toolchain.Len() > 0 {
		w.Key("toolchain")
		w.Bytes(a.Bytes(a.Toolchain))
	}
	if isELF {
		w.Key("entry_point")
		w.Uint(a.Entry)
		w.Key("file_type")
		w.Bytes(appendFileType(buf[:0], a.FileType))
		w.Key("machine")
		w.Bytes(appendMachine(buf[:0], a.Machine))
	}

	w.Key("memory_layout")
	w.BeginObject()
	for i := range a.Regions {
		r := &a.Regions[i]
		w.KeyBytes(a.Bytes(r.Name))
		w.BeginObject()
		w.Key("address")
		w.Uint(r.Origin)
		w.Key("limit_size")
		w.Uint(r.Length)
		w.Key("used_size")
		w.Uint(r.Used)
		w.Key("free_size")
		w.Int(r.Free())
		w.Key("utilization_percent")
		w.Float(r.Utilization())
		w.Key("type")
		switch {
		case !r.Inferred:
			w.Bytes(appendRegionType(buf[:0], r.Region))
		case r.Attr&xld.AttrW != 0:
			w.String("RAM")
		default:
			w.String("FLASH")
		}
		w.Key("sections")
		w.BeginArray()
		for j := range a.Sections {
			s := &a.Sections[j]
			if int(s.Region) == i {
				writeSection(w, a, s, s.Addr, s.MemSize)
			}
			if int(s.LoadRegion) == i {
				writeSection(w, a, s, s.LMA, s.Size)
			}
		}
		w.EndArray()
		w.EndObject()
	}
	w.EndObject()

	w.Key("symbols")
	w.BeginArray()
	for i := range a.Symbols {
		s := &a.Symbols[i]
		if !a.Sections[s.Sec].Resident {
			continue // The portal knows of the sections occupying memory alone.
		}
		w.BeginObject()
		w.Key("name")
		w.Bytes(a.Bytes(s.Name))
		w.Key("address")
		w.Uint(s.Value())
		w.Key("size")
		w.Uint(s.Size)
		w.Key("type")
		w.String(symTypeName(&s.Symbol))
		w.Key("binding")
		w.String(bindName(s.Bind))
		w.Key("section")
		w.Bytes(a.Bytes(a.Sections[s.Sec].Name))
		w.Key("source_file")
		w.Bytes(a.Bytes(s.File))
		w.Key("source_line")
		w.Uint(uint64(s.Line))
		w.EndObject()
	}
	w.EndArray()

	w.Key("program_headers")
	w.BeginArray()
	for i := range a.Progs {
		p := &a.Progs[i]
		w.BeginObject()
		w.Key("type")
		w.Bytes(appendProgType(buf[:0], p.Type, a.Machine))
		w.Key("offset")
		w.Uint(p.Off)
		w.Key("virt_addr")
		w.Uint(p.Vaddr)
		w.Key("phys_addr")
		w.Uint(p.Paddr)
		w.Key("file_size")
		w.Uint(p.SizeOnFile)
		w.Key("mem_size")
		w.Uint(p.Memsz)
		w.Key("flags")
		w.Bytes(appendProgFlags(buf[:0], p.Flags))
		w.Key("align")
		w.Uint(p.Align)
		w.EndObject()
	}
	w.EndArray()
	w.EndObject()
}

func writeSection(w *jsonx.Writer, a *footprint.Analysis, s *footprint.Section, addr, size uint64) {
	w.BeginObject()
	w.Key("name")
	w.Bytes(a.Bytes(s.Name))
	w.Key("address")
	w.Uint(addr)
	w.Key("size")
	w.Uint(size)
	w.Key("type")
	w.String(sectionType(s.Class))
	w.EndObject()
}

// sectionType returns the portal's type of a section of class c: "code",
// "data" (written at run time, .bss included) or "rodata".
func sectionType(c xobj.Class) string {
	switch c {
	case xobj.ClassCode:
		return "code"
	case xobj.ClassData, xobj.ClassBSS:
		return "data"
	}
	return "rodata"
}
