package agent

import "os"

func CheckCwd(cwd string) error {
	if _, err := os.Stat(cwd); os.IsNotExist(err) {
		return err
	}
	return nil
}

func CheckCommandArgs(args []string) error {
	if len(args) == 0 {
		return ErrInvalidCommand
	}
	return nil
}

func CheckInputCommandContext(cmdCtx commandContext) error {
	if err := CheckCwd(cmdCtx.Cwd); err != nil {
		return err
	}
	if err := CheckCommandArgs(cmdCtx.Args); err != nil {
		return err
	}
	return nil
}
