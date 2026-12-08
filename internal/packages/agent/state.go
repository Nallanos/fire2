package agent

import "errors"

var (
	ErrInvalidCommand = errors.New("invalid command")
	ErrInvalidCwd     = errors.New("invalid current working directory")
)

// defaultDir is where a command runs when the client gives no cwd. It must
// exist in the VM's rootfs, or every such command fails to start:
// rootfs/install-agent.sh creates it.
const defaultDir = "/home/user"
