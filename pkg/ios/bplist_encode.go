package ios

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"unicode/utf16"
)

// bplistUID represents an Apple binary plist UID object (type 0x80) used by NSKeyedArchiver references.
type bplistUID uint64

// EncodeBinaryPlist encodes a Go value tree into Apple binary plist (`bplist00`) format.
func EncodeBinaryPlist(root any) ([]byte, error) {
	var objects []any
	strIndex := make(map[string]int)

	var flatten func(v any) (int, error)
	flatten = func(v any) (int, error) {
		switch val := v.(type) {
		case string:
			if idx, ok := strIndex[val]; ok {
				return idx, nil
			}
			idx := len(objects)
			objects = append(objects, val)
			strIndex[val] = idx
			return idx, nil

		case []any:
			idx := len(objects)
			refs := make([]int, len(val))
			objects = append(objects, nil) // reserve slot
			for i, elem := range val {
				r, err := flatten(elem)
				if err != nil {
					return 0, err
				}
				refs[i] = r
			}
			objects[idx] = bplistArrayRefs(refs)
			return idx, nil

		case map[string]any:
			idx := len(objects)
			objects = append(objects, nil) // reserve slot
			keys := make([]string, 0, len(val))
			for k := range val {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			kRefs := make([]int, len(keys))
			vRefs := make([]int, len(keys))
			for i, k := range keys {
				kr, err := flatten(k)
				if err != nil {
					return 0, err
				}
				vr, err := flatten(val[k])
				if err != nil {
					return 0, err
				}
				kRefs[i] = kr
				vRefs[i] = vr
			}
			objects[idx] = bplistDictRefs{keys: kRefs, vals: vRefs}
			return idx, nil

		default:
			idx := len(objects)
			objects = append(objects, val)
			return idx, nil
		}
	}

	topIdx, err := flatten(root)
	if err != nil {
		return nil, err
	}

	refSize := minUnsignedByteSize(uint64(len(objects)))
	var buf bytes.Buffer
	buf.WriteString("bplist00")

	offsets := make([]uint64, len(objects))
	for i, obj := range objects {
		offsets[i] = uint64(buf.Len())
		if err := encodeBplistObject(&buf, obj, refSize); err != nil {
			return nil, err
		}
	}

	offsetTableStart := uint64(buf.Len())
	offsetIntSize := minUnsignedByteSize(offsetTableStart)
	for _, off := range offsets {
		writeSizedBigEndian(&buf, off, offsetIntSize)
	}

	// 32-byte trailer
	var trailer [32]byte
	trailer[6] = byte(offsetIntSize)
	trailer[7] = byte(refSize)
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(objects)))
	binary.BigEndian.PutUint64(trailer[16:24], uint64(topIdx))
	binary.BigEndian.PutUint64(trailer[24:32], offsetTableStart)
	buf.Write(trailer[:])

	return buf.Bytes(), nil
}

type bplistArrayRefs []int

type bplistDictRefs struct {
	keys []int
	vals []int
}

func minUnsignedByteSize(maxVal uint64) int {
	switch {
	case maxVal <= 0xff:
		return 1
	case maxVal <= 0xffff:
		return 2
	case maxVal <= 0xffffffff:
		return 4
	default:
		return 8
	}
}

func writeSizedBigEndian(buf *bytes.Buffer, val uint64, width int) {
	switch width {
	case 1:
		buf.WriteByte(byte(val))
	case 2:
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(val))
		buf.Write(b[:])
	case 4:
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(val))
		buf.Write(b[:])
	case 8:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], val)
		buf.Write(b[:])
	}
}

func writeBplistCountMarker(buf *bytes.Buffer, kind byte, count int) {
	if count < 15 {
		buf.WriteByte((kind << 4) | byte(count))
		return
	}
	buf.WriteByte((kind << 4) | 0x0f)
	writeBplistUint(buf, uint64(count))
}

func writeBplistUint(buf *bytes.Buffer, v uint64) {
	switch {
	case v <= 0xff:
		buf.WriteByte(0x10)
		buf.WriteByte(byte(v))
	case v <= 0xffff:
		buf.WriteByte(0x11)
		writeSizedBigEndian(buf, v, 2)
	case v <= 0xffffffff:
		buf.WriteByte(0x12)
		writeSizedBigEndian(buf, v, 4)
	default:
		buf.WriteByte(0x13)
		writeSizedBigEndian(buf, v, 8)
	}
}

func encodeBplistObject(buf *bytes.Buffer, obj any, refSize int) error {
	switch v := obj.(type) {
	case nil:
		buf.WriteByte(0x00)
	case bool:
		if v {
			buf.WriteByte(0x09)
		} else {
			buf.WriteByte(0x08)
		}
	case int:
		if v < 0 {
			buf.WriteByte(0x13)
			writeSizedBigEndian(buf, uint64(int64(v)), 8)
		} else {
			writeBplistUint(buf, uint64(v))
		}
	case int32:
		if v < 0 {
			buf.WriteByte(0x13)
			writeSizedBigEndian(buf, uint64(int64(v)), 8)
		} else {
			writeBplistUint(buf, uint64(v))
		}
	case int64:
		if v < 0 {
			buf.WriteByte(0x13)
			writeSizedBigEndian(buf, uint64(v), 8)
		} else {
			writeBplistUint(buf, uint64(v))
		}
	case uint64:
		writeBplistUint(buf, v)
	case float64:
		buf.WriteByte(0x23)
		writeSizedBigEndian(buf, math.Float64bits(v), 8)
	case bplistUID:
		width := minUnsignedByteSize(uint64(v))
		buf.WriteByte(0x80 | byte(width-1))
		writeSizedBigEndian(buf, uint64(v), width)
	case []byte:
		writeBplistCountMarker(buf, 0x4, len(v))
		buf.Write(v)
	case string:
		if isASCIIString(v) {
			writeBplistCountMarker(buf, 0x5, len(v))
			buf.WriteString(v)
		} else {
			u16 := utf16.Encode([]rune(v))
			writeBplistCountMarker(buf, 0x6, len(u16))
			for _, cp := range u16 {
				var b [2]byte
				binary.BigEndian.PutUint16(b[:], cp)
				buf.Write(b[:])
			}
		}
	case bplistArrayRefs:
		writeBplistCountMarker(buf, 0xa, len(v))
		for _, r := range v {
			writeSizedBigEndian(buf, uint64(r), refSize)
		}
	case bplistDictRefs:
		writeBplistCountMarker(buf, 0xd, len(v.keys))
		for _, kr := range v.keys {
			writeSizedBigEndian(buf, uint64(kr), refSize)
		}
		for _, vr := range v.vals {
			writeSizedBigEndian(buf, uint64(vr), refSize)
		}
	default:
		return fmt.Errorf("bplist encode: unsupported Go type %T", obj)
	}
	return nil
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// NSKeyedArchiver custom object wrappers for Apple DTX / XCTest RPCs.
type nsUUID [16]byte

type nsURL struct {
	Relative string
}

type nsErrorPlaceholder struct{}

type xcTestCapabilities struct {
	Capabilities map[string]any
}

type xcTestConfiguration struct {
	SessionIdentifier         nsUUID
	TestBundleURL             string
	TestBundleRelativePath    string
	TargetApplicationBundleID string
	ProductModuleName         string
}

// nsKeyedArchiver serializes Go values and Apple Foundation/XCTest objects into NSKeyedArchiver bplist00 bytes.
type nsKeyedArchiver struct {
	objects  []any
	classUID map[string]bplistUID
}

func newNSKeyedArchiver() *nsKeyedArchiver {
	return &nsKeyedArchiver{
		objects:  []any{"$null"},
		classUID: make(map[string]bplistUID),
	}
}

func (a *nsKeyedArchiver) addObj(v any) bplistUID {
	uid := bplistUID(len(a.objects))
	a.objects = append(a.objects, v)
	return uid
}

func (a *nsKeyedArchiver) ensureClass(name string, classes []string) bplistUID {
	if uid, ok := a.classUID[name]; ok {
		return uid
	}
	clsAny := make([]any, len(classes))
	for i, c := range classes {
		clsAny[i] = c
	}
	uid := a.addObj(map[string]any{
		"$classname": name,
		"$classes":   clsAny,
	})
	a.classUID[name] = uid
	return uid
}

func (a *nsKeyedArchiver) archiveValue(v any) bplistUID {
	switch val := v.(type) {
	case nil:
		return bplistUID(0) // $null
	case string, bool, int, int32, int64, uint64, float64, []byte:
		return a.addObj(val)

	case []string:
		elems := make([]any, len(val))
		for i, s := range val {
			elems[i] = a.archiveValue(s)
		}
		cls := a.ensureClass("NSArray", []string{"NSArray", "NSObject"})
		return a.addObj(map[string]any{
			"$class":     cls,
			"NS.objects": elems,
		})

	case []any:
		elems := make([]any, len(val))
		for i, elem := range val {
			elems[i] = a.archiveValue(elem)
		}
		cls := a.ensureClass("NSArray", []string{"NSArray", "NSObject"})
		return a.addObj(map[string]any{
			"$class":     cls,
			"NS.objects": elems,
		})

	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		kRefs := make([]any, len(keys))
		vRefs := make([]any, len(keys))
		for i, k := range keys {
			kRefs[i] = a.archiveValue(k)
			vRefs[i] = a.archiveValue(val[k])
		}
		cls := a.ensureClass("NSDictionary", []string{"NSDictionary", "NSObject"})
		return a.addObj(map[string]any{
			"$class":     cls,
			"NS.keys":    kRefs,
			"NS.objects": vRefs,
		})

	case map[string]string:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		kRefs := make([]any, len(keys))
		vRefs := make([]any, len(keys))
		for i, k := range keys {
			kRefs[i] = a.archiveValue(k)
			vRefs[i] = a.archiveValue(val[k])
		}
		cls := a.ensureClass("NSDictionary", []string{"NSDictionary", "NSObject"})
		return a.addObj(map[string]any{
			"$class":     cls,
			"NS.keys":    kRefs,
			"NS.objects": vRefs,
		})

	case nsUUID:
		cls := a.ensureClass("NSUUID", []string{"NSUUID", "NSObject"})
		raw := make([]byte, 16)
		copy(raw, val[:])
		return a.addObj(map[string]any{
			"$class":       cls,
			"NS.uuidbytes": raw,
		})

	case nsURL:
		cls := a.ensureClass("NSURL", []string{"NSURL", "NSObject"})
		rel := a.archiveValue(val.Relative)
		return a.addObj(map[string]any{
			"$class":      cls,
			"NS.base":     bplistUID(0),
			"NS.relative": rel,
		})

	case xcTestCapabilities:
		cls := a.ensureClass("XCTCapabilities", []string{"XCTCapabilities", "NSObject"})
		dictUID := a.archiveValue(val.Capabilities)
		return a.addObj(map[string]any{
			"$class":                  cls,
			"capabilities-dictionary": dictUID,
		})

	case xcTestConfiguration:
		cls := a.ensureClass("XCTestConfiguration", []string{"XCTestConfiguration", "NSObject"})
		sessUID := a.archiveValue(val.SessionIdentifier)
		urlUID := a.archiveValue(nsURL{Relative: val.TestBundleURL})
		relUID := a.archiveValue(val.TestBundleRelativePath)
		targetUID := bplistUID(0)
		if val.TargetApplicationBundleID != "" {
			targetUID = a.archiveValue(val.TargetApplicationBundleID)
		}
		prodUID := a.archiveValue(val.ProductModuleName)
		autoPathUID := a.archiveValue("/Developer/Library/PrivateFrameworks/XCTAutomationSupport.framework")
		aggUID := a.archiveValue(map[string]any{
			"XCSuiteRecordsKey": map[string]any{},
		})
		ideCapsUID := a.archiveValue(xcTestCapabilities{
			Capabilities: map[string]any{
				"XCTIssue capability":                      true,
				"daemon container sandbox extension":       true,
				"delayed attachment transfer":              true,
				"expected failure":                         true,
				"request diagnostics for specific devices": true,
				"skipped test capability":                  true,
				"test case run configurations":             true,
				"test iterations":                          true,
				"test timeout":                             true,
				"ubiquitous test identifier":               true,
			},
		})
		return a.addObj(map[string]any{
			"$class":                                  cls,
			"IDECapabilities":                         ideCapsUID,
			"sessionIdentifier":                       sessUID,
			"testBundleURL":                           urlUID,
			"testBundleRelativePath":                  relUID,
			"targetApplicationBundleID":               targetUID,
			"productModuleName":                       prodUID,
			"automationFrameworkPath":                 autoPathUID,
			"aggregateStatisticsBeforeCrash":          aggUID,
			"baselineFileRelativePath":                bplistUID(0),
			"baselineFileURL":                         bplistUID(0),
			"defaultTestExecutionTimeAllowance":       bplistUID(0),
			"disablePerformanceMetrics":               false,
			"emitOSLogs":                              false,
			"gatherLocalizableStringsData":            false,
			"initializeForUITesting":                  true,
			"maximumTestExecutionTimeAllowance":       bplistUID(0),
			"pathToXcodeReportingSocket":              bplistUID(0),
			"randomExecutionOrderingSeed":             bplistUID(0),
			"reportActivities":                        true,
			"reportResultsToIDE":                      true,
			"systemAttachmentLifetime":                int64(2),
			"targetApplicationArguments":              a.archiveValue([]string{}),
			"targetApplicationEnvironment":            bplistUID(0),
			"targetApplicationPath":                   a.archiveValue("/PLACEHOLDER_SCREEN"),
			"testApplicationDependencies":             a.archiveValue(map[string]any{}),
			"testApplicationUserOverrides":            bplistUID(0),
			"testExecutionOrdering":                   int64(0),
			"testTimeoutsEnabled":                     false,
			"testsDrivenByIDE":                        false,
			"testsMustRunOnMainThread":                true,
			"testsToRun":                              bplistUID(0),
			"testsToSkip":                             bplistUID(0),
			"treatMissingBaselinesAsFailures":         false,
			"userAttachmentLifetime":                  int64(1),
		})

	case nsKeyedCustomObject:
		supers := val.SuperClasses
		if len(supers) == 0 {
			supers = []string{val.ClassName, "NSObject"}
		}
		cls := a.ensureClass(val.ClassName, supers)
		obj := make(map[string]any, len(val.Fields)+1)
		obj["$class"] = cls
		keys := make([]string, 0, len(val.Fields))
		for k := range val.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			obj[k] = a.archiveValue(val.Fields[k])
		}
		return a.addObj(obj)

	default:
		return bplistUID(0)
	}
}

type nsKeyedCustomObject struct {
	ClassName    string
	SuperClasses []string
	Fields       map[string]any
}

// ArchiveNSKeyedObject serializes a Go/XCTest object into NSKeyedArchiver binary plist bytes.
func ArchiveNSKeyedObject(root any) ([]byte, error) {
	arch := newNSKeyedArchiver()
	rootUID := arch.archiveValue(root)
	plistRoot := map[string]any{
		"$version":  int64(100000),
		"$archiver": "NSKeyedArchiver",
		"$top": map[string]any{
			"root": rootUID,
		},
		"$objects": arch.objects,
	}
	return EncodeBinaryPlist(plistRoot)
}
