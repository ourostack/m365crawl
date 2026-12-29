//go:build windows

package fileprivacy

import (
	"encoding/binary"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	uncheckableACL = "its access list has an entry m365crawl can't check"
	incompleteACL  = "your account and SYSTEM must both have full access to it"
	uninheritedACL = "files created in it would not inherit access for both your account and SYSTEM"
)

// ValidateACLInAllocation allows access for only the user and SYSTEM.
func ValidateACLInAllocation(base unsafe.Pointer, size uint64, address uintptr, user, system *windows.SID, directory, requireFileInheritance bool) bool {
	return ValidateACL(aclInAllocation(base, size, address), user, system, directory, requireFileInheritance)
}

// aclInAllocation returns nil for a list that doesn't lie within the allocation.
func aclInAllocation(base unsafe.Pointer, size uint64, address uintptr) []byte {
	origin := uintptr(base)
	if size < 8 || size > uint64(^uint(0)>>1) || address < origin || uint64(address-origin) > size-8 {
		return nil
	}
	data := unsafe.Slice((*byte)(base), int(size))
	start := int(address - origin)
	length := int(binary.LittleEndian.Uint16(data[start+2 : start+4]))
	if length < 8 || length > len(data)-start {
		return nil
	}
	return data[start : start+length]
}

// ValidateACL allows access for only the user and SYSTEM.
func ValidateACL(data []byte, user, system *windows.SID, directory, requireFileInheritance bool) bool {
	return aclReason(data, user, system, nil, directory, requireFileInheritance) == ""
}

// aclReason says why an access list is not private, or "" when it is. Administrators may have access
// only when their SID is given.
func aclReason(data []byte, user, system, administrators *windows.SID, directory, requireFileInheritance bool) string {
	if len(data) < 8 || len(data)%4 != 0 || len(data) != int(binary.LittleEndian.Uint16(data[2:4])) ||
		(data[0] != 2 && data[0] != 4) || data[1] != 0 || binary.LittleEndian.Uint16(data[6:8]) != 0 ||
		user == nil || system == nil || !user.IsValid() || !system.IsValid() {
		return uncheckableACL
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count == 0 || count > (len(data)-8)/16 {
		return uncheckableACL
	}
	userAllowed, systemAllowed, userInherited, systemInherited := false, false, false, false
	offset := 8
	for i := 0; i < count; i++ {
		if len(data)-offset < 16 {
			return uncheckableACL
		}
		length := int(binary.LittleEndian.Uint16(data[offset+2 : offset+4]))
		if length < 16 || length%4 != 0 || length > len(data)-offset {
			return uncheckableACL
		}
		ace := data[offset : offset+length]
		offset += length
		flags := ace[1]
		const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
		if ace[0] != windows.ACCESS_ALLOWED_ACE_TYPE ||
			flags & ^uint8(inherit|windows.INHERIT_ONLY_ACE|windows.INHERITED_ACE) != 0 ||
			(!directory && flags & ^uint8(windows.INHERITED_ACE) != 0) ||
			(flags&windows.INHERIT_ONLY_ACE != 0 && flags&inherit == 0) {
			return uncheckableACL
		}
		if ace[9] > 15 || len(ace)-8 != 8+4*int(ace[9]) {
			return uncheckableACL
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace[8]))
		if ace[8] != 1 || !sid.IsValid() {
			return uncheckableACL
		}
		isUser, isSystem := sid.Equals(user), sid.Equals(system)
		if !isUser && !isSystem {
			if administrators != nil && sid.Equals(administrators) {
				continue
			}
			return "its access list also lets in " + TrusteeName(sid)
		}
		if mask := binary.LittleEndian.Uint32(ace[4:8]); mask != windows.GENERIC_ALL && mask != 0x1f01ff {
			if administrators != nil {
				continue // Another entry may still give full access.
			}
			return incompleteACL
		}
		if flags&windows.INHERIT_ONLY_ACE == 0 {
			userAllowed = userAllowed || isUser
			systemAllowed = systemAllowed || isSystem
		}
		if flags&windows.OBJECT_INHERIT_ACE != 0 {
			userInherited = userInherited || isUser
			systemInherited = systemInherited || isSystem
		}
	}
	for _, spare := range data[offset:] {
		if spare != 0 {
			return uncheckableACL
		}
	}
	if !userAllowed || !systemAllowed {
		return incompleteACL
	}
	if requireFileInheritance && (!userInherited || !systemInherited) {
		return uninheritedACL
	}
	return ""
}

// TrusteeName names an account the way Windows shows it, or gives its SID when it has no name.
func TrusteeName(sid *windows.SID) string {
	account, domain, _, err := sid.LookupAccount("")
	switch {
	case err != nil:
		return sid.String()
	case domain == "":
		return account
	default:
		return domain + `\` + account
	}
}
