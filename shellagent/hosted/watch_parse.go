package hosted

import (
	"encoding/binary"
	"unicode/utf16"
)

// Platform event decoding shared by the native watchers, kept free of
// build tags so every platform's logic is tested on every platform.

// ---- Linux inotify (inotify(7)); the values are the same on every arch ----

const (
	inAccess      = 0x00000001
	inModify      = 0x00000002
	inAttrib      = 0x00000004
	inCloseWrite  = 0x00000008
	inMovedFrom   = 0x00000040
	inMovedTo     = 0x00000080
	inCreate      = 0x00000100
	inDelete      = 0x00000200
	inDeleteSelf  = 0x00000400
	inMoveSelf    = 0x00000800
	inUnmount     = 0x00002000
	inQOverflow   = 0x00004000
	inIgnored     = 0x00008000
	inOnlyDir     = 0x01000000
	inDontFollow  = 0x02000000
	inExclUnlink  = 0x04000000
	inIsDir       = 0x40000000
	inotifyHeader = 16

	// inotifyWatchMask is what each folder watch asks for.
	inotifyWatchMask = inModify | inAttrib | inCloseWrite | inMovedFrom | inMovedTo | inCreate | inDelete |
		inDeleteSelf | inMoveSelf | inOnlyDir | inDontFollow | inExclUnlink
)

type inotifyEvent struct {
	wd     int32
	mask   uint32
	cookie uint32
	name   string
}

// parseInotify decodes a read(2) buffer of struct inotify_event records
// (native byte order; every Linux target the agent ships is little-endian).
func parseInotify(buf []byte) []inotifyEvent {
	var events []inotifyEvent
	for len(buf) >= inotifyHeader {
		length := binary.LittleEndian.Uint32(buf[12:16])
		if uint64(len(buf)) < inotifyHeader+uint64(length) {
			break
		}
		name := buf[inotifyHeader : inotifyHeader+length]
		for i, b := range name {
			if b == 0 {
				name = name[:i]
				break
			}
		}
		events = append(events, inotifyEvent{
			wd:     int32(binary.LittleEndian.Uint32(buf[0:4])),
			mask:   binary.LittleEndian.Uint32(buf[4:8]),
			cookie: binary.LittleEndian.Uint32(buf[8:12]),
			name:   string(name),
		})
		buf = buf[inotifyHeader+length:]
	}
	return events
}

// inotifyOp maps an event mask to a change op ("" for none).
func inotifyOp(mask uint32) string {
	switch {
	case mask&inCreate != 0:
		return watchCreate
	case mask&(inMovedFrom|inMovedTo) != 0:
		return watchRename
	case mask&inDelete != 0:
		return watchRemove
	case mask&(inModify|inCloseWrite|inAttrib) != 0:
		return watchWrite
	}
	return ""
}

// ---- Windows ReadDirectoryChangesW (FILE_NOTIFY_INFORMATION) ----

const (
	fileActionAdded          = 1
	fileActionRemoved        = 2
	fileActionModified       = 3
	fileActionRenamedOldName = 4
	fileActionRenamedNewName = 5
)

type windowsNotify struct {
	action uint32
	// name is relative to the watched folder, with backslashes.
	name string
}

// parseNotifyInformation decodes a ReadDirectoryChangesW buffer.
func parseNotifyInformation(buf []byte) []windowsNotify {
	var events []windowsNotify
	for offset := 0; offset+12 <= len(buf); {
		next := binary.LittleEndian.Uint32(buf[offset:])
		action := binary.LittleEndian.Uint32(buf[offset+4:])
		length := int(binary.LittleEndian.Uint32(buf[offset+8:]))
		start := offset + 12
		if length%2 != 0 || start+length > len(buf) {
			break
		}
		units := make([]uint16, length/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(buf[start+2*i:])
		}
		events = append(events, windowsNotify{action: action, name: string(utf16.Decode(units))})
		if next == 0 {
			break
		}
		offset += int(next)
	}
	return events
}

func windowsOp(action uint32) string {
	switch action {
	case fileActionAdded:
		return watchCreate
	case fileActionRemoved:
		return watchRemove
	case fileActionModified:
		return watchWrite
	case fileActionRenamedOldName, fileActionRenamedNewName:
		return watchRename
	}
	return ""
}

// ---- macOS FSEvents (FSEvents.h kFSEventStreamEventFlag*) ----

const (
	fseMustScanSubDirs = 0x00000001
	fseUserDropped     = 0x00000002
	fseKernelDropped   = 0x00000004
	fseRootChanged     = 0x00000020
	fseItemCreated     = 0x00000100
	fseItemRemoved     = 0x00000200
	fseInodeMetaMod    = 0x00000400
	fseItemRenamed     = 0x00000800
	fseItemModified    = 0x00001000
	fseFinderInfoMod   = 0x00002000
	fseChangeOwner     = 0x00004000
	fseXattrMod        = 0x00008000
)

// fseventsOverflow reports whether flags mean events were lost.
func fseventsOverflow(flags uint32) bool {
	return flags&(fseMustScanSubDirs|fseUserDropped|fseKernelDropped|fseRootChanged) != 0
}

// fseventsOp maps one FSEvents item event to a change op ("" for none).
// FSEvents folds every flag a path collected within its latency into one
// event, so whether the path exists now decides between create and remove.
func fseventsOp(flags uint32, exists bool) string {
	switch {
	case flags&fseItemRemoved != 0 && !exists:
		// Checked first: a path renamed earlier keeps the renamed flag.
		return watchRemove
	case flags&fseItemRenamed != 0:
		return watchRename
	case flags&fseItemCreated != 0 && exists:
		if flags&fseItemRemoved != 0 {
			// Removed and created again: the content changed.
			return watchWrite
		}
		return watchCreate
	case flags&fseItemCreated != 0:
		// Created and gone again within the latency.
		return watchRemove
	case flags&(fseItemModified|fseInodeMetaMod|fseFinderInfoMod|fseChangeOwner|fseXattrMod) != 0:
		return watchWrite
	}
	return ""
}
