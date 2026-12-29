package erasure

import "os"

// SetSync replaces how j syncs an appended record.
func SetSync(j *Journal, sync func(*os.File) error) { j.syncFile = sync }
