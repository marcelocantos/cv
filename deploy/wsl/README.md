# Cold start for the dedicated cv-runner distro

WSL attaches the registered distro VHD as root before it executes the
boot command. Its Linux device number depends on which distro starts
first. Leave Windows automount, fstab processing and interop disabled.
Do not mount the VHD a second time or start another distro to reserve a
device number. The hook accepts only the enrolled ext4 UUID at /.

Build this directory on Linux with Go or cross-build with
`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o cv-wsl ./deploy/wsl`.
Install it as root at /usr/local/sbin/cv-wsl (0755). On an already
verified, idle installation, record the root UUID from
`blkid -p -s UUID -o value "$(findmnt -nro SOURCE -t ext4 -M /)"`
in /etc/cv-root-uuid. Save the names from
`ls -1 /home/cv/workspace/workspaces` in /etc/cv-workspaces, one per
line. Both files must be root-owned and readable by cv. Enrol the cv
user in group kvm.

## Enroll existing workspaces before the first restart

Keep the runner idle and install the matching cv binary along with the
hook. Older cv versions drop the birth times when saving a record.
Verify the root UUID and confirm every tree is the original, including
slots added since enrollment. While still on that boot, run
`wsl -d cv-runner -u cv --cd /home/cv -- /usr/local/sbin/cv-wsl anchor`.
This is a one-time operator assertion of ownership. Never schedule it at
boot or run it as a repair after an unverified restart. Device numbers
can recur, and an earlier hook may already have rewritten them.

The command checks the recorded path, both device numbers and both
inodes. It adds `directory_birth_ns` and `record_parent_birth_ns` to
legacy records, saving each atomically before returning. It refuses a
changed device, a partial pair or a conflicting timestamp. Neither
directory may be newer than the last write of tree.json. Equal timestamps
can occur within one filesystem tick, so this check cannot prove ownership
on its own. An interrupted
enrollment can resume on the same verified boot. If ownership is uncertain,
preserve the old slot separately and provision a fresh workspace.

Back up /etc/wsl.conf and add the following section.

```ini
[boot]
command=/usr/local/sbin/cv-wsl boot
```

In the coordinator's runners.json, keep the destination and project grants.
Set the runner command to
`wsl -d cv-runner -u cv --cd /home/cv -- /usr/local/sbin/cv-wsl serve`.
The first connection starts the distro. No Windows sign-in task, permanent
shell or systemd service is required for this path.

At boot the hook loads kvm_amd or kvm_intel if the device is absent,
restores group access to /dev/kvm and runs the record
migration as cv. It checks every enrolled slot is present and processes
additional slots too. Only the two directory device fields can change.
The saved devices must agree. Even if the device is unchanged, the path,
both inodes and both nonzero directory birth times must match. A build
can rewrite or remove every cached file without changing either directory's
birth time. Per-file identities stay untouched so cv rechecks files after
a device change.

## Diagnosis

Run `wsl -d cv-runner -u cv --cd /home/cv -- /usr/local/sbin/cv-wsl check`.
The same check gates every SSH session. A failure goes to stderr for the
coordinator log. The boot result is in /run/cv-boot until the distro stops.
A missing result means the boot hook did not finish. Check /etc/wsl.conf
and the executable first. For KVM errors check the device and group
membership. For UUID, inode or birth mismatches verify the attached distro.
Never copy current identities into an old record. The hook requires ext4
with birth time support. On a filesystem without it, the standalone runner
uses a fresh directory for each subsequent submission. It leaves the old
trees for manual inspection and cleanup.

After repair, wait for runner and lab jobs to drain before terminating the
distro and checking again. To roll back, restore the previous coordinator
command and /etc/wsl.conf while idle. Keep a backup of the anchored
records before downgrading cv. A record that has lost its birth times
cannot be rebound at boot.
