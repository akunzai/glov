package unattend

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// TimeZone is the ID of one of the host's time zones, in any case, as Windows
// spells it; an empty id asks for the host's own.
func TimeZone(id string) (string, error) {
	if id == "" {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\TimeZoneInformation`, registry.QUERY_VALUE)
		if err != nil {
			return "", fmt.Errorf("this PC's time zone: %w", err)
		}
		defer k.Close()
		if id, _, err = k.GetStringValue("TimeZoneKeyName"); err != nil {
			return "", fmt.Errorf("this PC's time zone: %w (pass --time-zone)", err)
		}
	}
	// https://learn.microsoft.com/en-us/windows/win32/api/timezoneapi/ns-timezoneapi-dynamic_time_zone_information
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Time Zones`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return "", err
	}
	defer k.Close()
	zones, err := k.ReadSubKeyNames(-1)
	if len(zones) == 0 {
		return "", errors.Join(errors.New("this PC's time zones cannot be listed"), err)
	}
	if i := slices.IndexFunc(zones, func(z string) bool { return strings.EqualFold(z, id) }); i >= 0 {
		return zones[i], nil
	}
	return "", fmt.Errorf("unknown Windows time zone %s: want an ID such as Taipei Standard Time; see `tzutil /l`", id)
}
