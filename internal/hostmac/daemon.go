package hostmac

import (
	"fmt"
	"os/user"
)

// daemonUser is the account a LaunchDaemon runs as, and its primary group.
type daemonUser struct {
	Username  string
	GroupName string
}

// currentUser returns the account krapow runs as. A daemon plist names that
// account in UserName and GroupName, so launchd starts the runner as it.
func currentUser() (daemonUser, error) {
	u, err := user.Current()
	if err != nil {
		return daemonUser{}, fmt.Errorf("look up current user: %w", err)
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		return daemonUser{}, fmt.Errorf("look up primary group %s: %w", u.Gid, err)
	}
	return daemonUser{Username: u.Username, GroupName: g.Name}, nil
}
