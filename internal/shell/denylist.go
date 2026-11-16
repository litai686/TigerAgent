package shell

// BannedCommands is the default deny-list for the agent's bash tool. It lives
// here (not in internal/agent/tools) so other agent-side executors can share
// one list without importing the tools package.
//
// The desktop terminal deliberately does NOT use it: the terminal exists to
// install software and start dev servers, so `curl`, `apt`, `systemctl`, `ssh`
// and friends must work there. Only the agent's bash tool enforces this list.
// See docs/terminal-management-plan.md (decision D2, revised 2026-11-15).
//
// The list deliberately covers the highest-blast-radius commands (privilege
// escalation, package managers, service managers, disk/network configuration,
// remote transfer) rather than trying to be a sandbox. It is a guard rail, not
// a security boundary.
var BannedCommands = []string{
	// Network/Download tools
	"alias",
	"aria2c",
	"axel",
	"chrome",
	"curl",
	"curlie",
	"firefox",
	"http-prompt",
	"httpie",
	"links",
	"lynx",
	"nc",
	"safari",
	"scp",
	"ssh",
	"telnet",
	"w3m",
	"wget",
	"xh",

	// System administration
	"doas",
	"su",
	"sudo",

	// Package managers
	"apk",
	"apt",
	"apt-cache",
	"apt-get",
	"dnf",
	"dpkg",
	"emerge",
	"home-manager",
	"makepkg",
	"opkg",
	"pacman",
	"paru",
	"pkg",
	"pkg_add",
	"pkg_delete",
	"portage",
	"rpm",
	"yay",
	"yum",
	"zypper",

	// System modification
	"at",
	"batch",
	"chkconfig",
	"crontab",
	"fdisk",
	"mkfs",
	"mount",
	"parted",
	"service",
	"systemctl",
	"umount",

	// Network configuration
	"firewall-cmd",
	"ifconfig",
	"ip",
	"iptables",
	"netstat",
	"pfctl",
	"route",
	"ufw",
}

// DefaultBlockFuncs returns the standard deny-list matchers for the agent's
// bash tool.
//
// allowAll mirrors options.bash_allow_all: true returns nil, which disables
// deny-list enforcement entirely (including the recursive script-dispatch
// check in run.go). The desktop terminal does not call this at all.
func DefaultBlockFuncs(allowAll bool) []BlockFunc {
	if allowAll {
		return nil
	}
	return []BlockFunc{
		CommandsBlocker(BannedCommands),

		// Argument-level blockers stay commented out in the original bash tool
		// so package-manager installs are not silently allowed either. Keep
		// the same policy here; enable only with a deliberate decision.
		//
		// shell.ArgumentsBlocker("apk", []string{"add"}, nil),
		// shell.ArgumentsBlocker("apt", []string{"install"}, nil),
		// shell.ArgumentsBlocker("apt-get", []string{"install"}, nil),
		// shell.ArgumentsBlocker("dnf", []string{"install"}, nil),
		// shell.ArgumentsBlocker("pacman", nil, []string{"-S"}),
		// shell.ArgumentsBlocker("pkg", []string{"install"}, nil),
		// shell.ArgumentsBlocker("yum", []string{"install"}, nil),
		// shell.ArgumentsBlocker("zypper", []string{"install"}, nil),
		//
		// shell.ArgumentsBlocker("brew", []string{"install"}, nil),
		// shell.ArgumentsBlocker("cargo", []string{"install"}, nil),
		// shell.ArgumentsBlocker("gem", []string{"install"}, nil),
		// shell.ArgumentsBlocker("go", []string{"install"}, nil),
		// shell.ArgumentsBlocker("npm", []string{"install"}, []string{"--global"}),
		// shell.ArgumentsBlocker("npm", []string{"install"}, []string{"-g"}),
		// shell.ArgumentsBlocker("pip", []string{"install"}, []string{"--user"}),
		// shell.ArgumentsBlocker("pip3", []string{"install"}, []string{"--user"}),
		// shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"--global"}),
		// shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"-g"}),
		// shell.ArgumentsBlocker("yarn", []string{"global", "add"}, nil),
		//
		// `go test -exec` can run arbitrary commands.
		// shell.ArgumentsBlocker("go", []string{"test"}, []string{"-exec"}),
	}
}
