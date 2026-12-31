package platform

import (
	"os"
	"strings"
)

func IsBasetenWorkspace(workspace string) bool {
	return strings.HasPrefix(workspace, "baseten-")
}

func Baseten() bool {
	return IsBasetenWorkspace(os.Getenv("BL_WORKSPACE"))
}
