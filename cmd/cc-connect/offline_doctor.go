package main

// Only the offline diagnostic entries bypass normal startup. The legacy
// user-isolation audit can run probes and write reports, so retain its existing
// startup behavior. Do not move other daemon operations ahead of logging.
func isOfflineDoctorCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "doctor" {
		return len(args) == 1 || args[1] != "user-isolation"
	}
	return len(args) > 1 && args[0] == "daemon" && args[1] == "doctor"
}
