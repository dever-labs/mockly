package pack_test

import "runtime"

// posixPerms says whether POSIX permission bits mean anything here. On
// Windows, Mode().Perm() reflects only the read-only attribute (0444 or 0666
// for a file, 0555 or 0777 for a directory), so a test asserting a mode such
// as 0644 or 0600 checks nothing there and fails; those assertions run
// elsewhere only.
var posixPerms = runtime.GOOS != "windows"
