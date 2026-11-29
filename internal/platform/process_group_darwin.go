package platform

import "golang.org/x/sys/unix"

func processGroupHasNoLiveMembers(pgid int) bool {
	// Darwin can report EPERM when the group contains only zombies.
	const zombie = 5 // SZOMB in <sys/proc.h>
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false
	}
	for _, member := range members {
		if member.Proc.P_stat != zombie {
			return false
		}
	}
	return true
}
