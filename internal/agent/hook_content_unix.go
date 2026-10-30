//go:build unix

package agent

import (
	"os"

	"golang.org/x/sys/unix"
)

func openHookContentFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
}
