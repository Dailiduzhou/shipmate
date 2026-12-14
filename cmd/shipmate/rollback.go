package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
)

func (c *cli) rollback(ctx context.Context, args []string) error {
	f := c.flags("rollback")
	bin := f.String("deployer-bin", "student-deployer", "部署器路径")
	yes := f.Bool("yes", false, "直接确认回滚")
	if err := parse(f, args); err != nil {
		return err
	}
	s, err := readStatus(ctx, *bin)
	if err != nil {
		return err
	}
	c.printSlots(s)
	if s.Previous.Slot == "" {
		return errReported
	}
	if !*yes && !c.confirm("ROLLBACK") {
		return errors.New("已取消回滚")
	}
	cmd := deployer(ctx, *bin, "rollback")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err = cmd.Run()
	fmt.Fprint(c.out, c.redact.RedactString(out.String()))
	fmt.Fprint(c.errOut, c.redact.RedactString(stderr.String()))
	return err
}
