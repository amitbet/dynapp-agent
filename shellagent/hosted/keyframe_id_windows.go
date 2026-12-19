package hosted

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
)

func keyframeID(file *os.File, _ os.FileInfo) string {
	var st windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &st) != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow)
}
