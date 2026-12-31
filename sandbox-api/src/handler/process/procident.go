package process

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// processStartTicks is when the kernel started pid, in clock ticks since boot
// (field 22 of /proc/<pid>/stat), or 0 where it cannot be read. Unlike the
// command line it does not change when the shell execs its last command, and a
// later process that gets the same PID has a later start time.
func processStartTicks(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// The command name, in parentheses, may hold spaces: count from after it.
	stat := string(data)
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0
	}
	// Fields after the name start with the state, field 3; starttime is 22.
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 20 {
		return 0
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0
	}
	return ticks
}

// sameProcess reports whether the process running as pid is the one a record
// describes. Its kernel start time decides when the record has one; records
// written before it was kept fall back to comparing the command line, which a
// shell that execs its last command defeats.
func sameProcess(pid int, st ProcessState) bool {
	if st.ProcessStartTicks != 0 {
		if ticks := processStartTicks(pid); ticks != 0 {
			return ticks == st.ProcessStartTicks
		}
	}
	return verifyProcessCommand(pid, st.Command)
}

func newRecordID() string {
	return uuid.NewString()
}
