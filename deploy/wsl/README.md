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
user in group kvm. Back up /etc/wsl.conf and add the following section.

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
The directory path, both inode numbers and agreement of the saved device
numbers are mandatory. When the device changes, at least one cached file
must survive and every surviving cached file must still have its saved
inode on the root filesystem. A missing or empty cache provides no
independent evidence against directory inode reuse, so migration stops. Per-file cache entries retain their previous
identities so cv rechecks files when the device changes.

## Diagnosis

Run `wsl -d cv-runner -u cv --cd /home/cv -- /usr/local/sbin/cv-wsl check`.
The same check gates every SSH session. A failure goes to stderr for the
coordinator log. The boot result is in /run/cv-boot until the distro stops.
A missing result means the boot hook did not finish. Check /etc/wsl.conf
and the executable first. For KVM errors check the device and group
membership. For UUID or inode mismatches verify the attached distro and
recover the original workspace from backup. Never bless a replacement
directory by copying its current inode into a record.

After repair, wait for runner and lab jobs to drain before terminating the
distro and checking again. To roll back, restore the previous coordinator
command and /etc/wsl.conf while idle. The cv record format is unchanged.
