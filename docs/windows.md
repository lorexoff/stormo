# A Windows computer as a node

Stormo does not run on Windows itself. A Windows 11 computer can be a node through WSL 2, which is a real Linux: jobs
run there as on any Linux node. It cannot run what needs Windows or macOS.

## Ubuntu

In a terminal of Windows as administrator, then restart when it asks:

```powershell
wsl --install -d Ubuntu
```

In Ubuntu, make a user that is not `root`: Stormo does not install a service for `root`, and databases refuse it too.
Install what your jobs need, such as Node or Docker, and the Linux version of [Stormo](install.md). Let the services of
the user run while nobody is logged in:

```sh
sudo loginctl enable-linger "$USER"
```

Then [join as a node](quick-start.md#join) and make it [start by itself](operations.md#services). The
coordinator must be reachable from Ubuntu: a name that ends in `.local` did not work for us, an address did. The node opens the connection, so
Windows needs no open port.

## Keep Ubuntu on

Windows turns Ubuntu off some seconds after its last window closes, and the node goes offline. This task keeps it on,
also after a restart and before anybody logs in. In PowerShell as administrator, with the user that has Ubuntu:

```powershell
$run = New-ScheduledTaskAction -Execute 'C:\Program Files\WSL\wsl.exe' -Argument '-d Ubuntu --exec /usr/bin/sleep infinity'
$when = @((New-ScheduledTaskTrigger -AtStartup),
  (New-ScheduledTaskTrigger -Once -At (Get-Date).Date -RepetitionInterval (New-TimeSpan -Minutes 1)))
$how = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew `
  -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable
$who = New-ScheduledTaskPrincipal -UserId "$env:COMPUTERNAME\$env:USERNAME" -LogonType S4U
Register-ScheduledTask -TaskName 'Stormo - keep Ubuntu running' -Action $run -Trigger $when -Settings $how -Principal $who
```

`Unregister-ScheduledTask -TaskName 'Stormo - keep Ubuntu running'` takes it away.

## Laptops as nodes

A laptop must not sleep: in a terminal as administrator, `powercfg /change standby-timeout-ac 0`, and "Do nothing" for
the closed lid in the power options.

That may not be enough. Software of the maker of the computer can put it to sleep or hibernate it by itself: we have seen
it on a laptop that went offline for days. Turn hibernation off:

```powershell
powercfg /hibernate off
```

This also turns Fast Startup off. To see what happened, open Event Viewer, Windows Logs, System, and look at the events of
Kernel-Power: 42 says that the computer went to sleep, 187 that a program asked for it, and its Details tab names the
program. Or in PowerShell:

```powershell
Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Microsoft-Windows-Kernel-Power'; Id=42,187} -MaxEvents 20 |
  ForEach-Object ToXml
```

## A new address of the coordinator

WSL 2 with its default network, NAT, cannot resolve `.local`. A node there finds a new address of the coordinator only
through a DNS name, a VPN address that Windows can reach, or not at all. Reserve the address of the coordinator in the
router: [another address](operations.md#another-address).

## Good to know

- Ubuntu gets half of the memory of the computer. `stormo status` shows what the node offers.
- Keep projects and the home of Stormo in Ubuntu's own disk, where they are by default, not under `/mnt/c`.
- `/tmp` in Ubuntu is emptied when it starts.
- A job can reach the Windows disk. If others send jobs to this computer, [close
  it](office.md#what-it-does-not-protect-from).

Tried with Windows 11 Home and Pro, WSL 2.7 and 3.0, Ubuntu 26.04, on two laptops with Intel processors: a restart of
Windows, `wsl --shutdown`, a node killed in the middle of a job, and a service with Docker.
