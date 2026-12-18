package service

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/inzone"
)

// Where the memory of a zone and of the machine is read. Tests point them
// elsewhere.
var (
	scratchGroups  = userGroups
	scratchMeminfo = "/proc/meminfo"
)

// imageScratchSpare is what must stay free, in the zone and on the
// machine, beyond the most that a save in the RAM scratch may take.
const imageScratchSpare = 256 << 20

// imageScratchMemory says whether a save in the RAM scratch of zone uid
// may start: the zone's user manager, under its memory cap (memory.max)
// with what it takes now (memory.current), and the machine
// (MemAvailable), must each have room for the save's own cap and
// imageScratchSpare more. What cannot be read counts as no room. It only
// reads files.
func imageScratchMemory(uid int) error {
	group := fmt.Sprintf("%s/user-%d.slice/user@%d.service", scratchGroups, uid, uid)
	limit, errLimit := os.ReadFile(group + "/memory.max")
	current, errCurrent := os.ReadFile(group + "/memory.current")
	meminfo, errMeminfo := os.ReadFile(scratchMeminfo)
	if err := errors.Join(errLimit, errCurrent, errMeminfo); err != nil {
		return fmt.Errorf("%w: %w", errImageScratchMemory, err)
	}
	return scratchMemoryFits(string(limit), string(current), string(meminfo), uint64(inzone.ImageScratchMemoryMax)+imageScratchSpare)
}

// scratchMemoryFits checks need bytes against a zone's memory.max and
// memory.current and the machine's /proc/meminfo. A memory.max of "max"
// sets no limit of the zone's own.
func scratchMemoryFits(limit, current, meminfo string, need uint64) error {
	used, ok := cgroupBytes(current)
	if !ok {
		return fmt.Errorf("%w: the zone's memory in use is unknown", errImageScratchMemory)
	}
	if limit = strings.TrimSpace(limit); limit != "max" {
		most, ok := cgroupBytes(limit)
		if !ok {
			return fmt.Errorf("%w: the zone's memory limit is unknown", errImageScratchMemory)
		}
		if used > most || most-used < need {
			return fmt.Errorf("%w: the zone has %d bytes free under its limit, %d are needed", errImageScratchMemory, bytesFree(most, used), need)
		}
	}
	available, ok := memAvailable(meminfo)
	if !ok {
		return fmt.Errorf("%w: the machine's available memory is unknown", errImageScratchMemory)
	}
	if available < need {
		return fmt.Errorf("%w: the machine has %d bytes available, %d are needed", errImageScratchMemory, available, need)
	}
	return nil
}

func bytesFree(most, used uint64) uint64 {
	if used > most {
		return 0
	}
	return most - used
}

// cgroupBytes reads a number of bytes as a control group file holds it.
func cgroupBytes(content string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(content), 10, 64)
	return n, err == nil
}

// memAvailable reads MemAvailable of /proc/meminfo, in bytes.
func memAvailable(meminfo string) (uint64, bool) {
	for line := range strings.SplitSeq(meminfo, "\n") {
		rest, found := strings.CutPrefix(line, "MemAvailable:")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, false
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		if kib > math.MaxUint64/1024 {
			return math.MaxUint64, true
		}
		return kib * 1024, true
	}
	return 0, false
}
