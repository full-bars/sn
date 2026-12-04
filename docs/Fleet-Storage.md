# Fleet Storage

`provider fleet storage` prepares the local journals a mainnet `provider fleet` write opens, and the one storage declaration those writes name. Run it once, on the machine that will sign the writes, before the first `register`, `publish`, `bind` or `revoke`.

The three steps read no seed, open no network and send nothing. They write only below the provider state directory.

| Path below the state directory | Written by | Read by |
| --- | --- | --- |
| `fleet-mainnet-recovery/` | `apply` | `register`, `publish`, `bind`, `revoke` |
| `fleet-native/` | `apply` | `register` |
| `fleet-custody/` | `request`, `plan`, `apply` | the three steps |
| `fleet-custody/durable-volumes.json` | `apply` | every later fleet write, through `--durable-volumes` |

`register` opens both journals, and the other three writes open the recovery journal alone. The declaration lists both roots, which is why it has to come from this command.

## Before you start

- Run the steps on Linux with ext4, xfs or btrfs, or on macOS with a local APFS volume that enforces ownership. Anywhere else the command refuses, as the mainnet writes do.
- Create the state directory and set it for these steps and for every later fleet write:

```bash
mkdir -p -m 700 ~/.urnetwork
export URNETWORK_STATE_DIR="$HOME/.urnetwork"
```

- Read the mount point, uuid and type of the filesystem that holds it. On Linux:

```bash
findmnt -no TARGET,UUID,FSTYPE -T "$URNETWORK_STATE_DIR"
```

On macOS the data volume is `/System/Volumes/Data`. The state directory has to sit at its path below that volume, and the uuid comes from `diskutil info -plist /System/Volumes/Data`. The exact commands are in [Preparing storage for mainnet writes](https://github.com/full-bars/sn/blob/main/miner/FLEET-MAINNET-RUNTIME.md#preparing-storage-for-mainnet-writes).
- Leave room for each journal: 128 MiB free and 16,384 free inodes. A reserve below either floor is refused.
- Know that both statements below are true. A local check cannot establish either one, so the request only records what you state.
  - `--former-writers-stopped` says nothing else writes these journal directories, and no other machine signs with this fleet's keys.
  - `--no-previous-owner-state` says these signers have no earlier mainnet fleet journal anywhere.
  If either one is false, do not prepare new storage. A journal that holds history can only continue where it is.
- Keep testnet fleet writes in another state directory. They use `fleet-native` too, and a directory holding a testnet journal cannot be prepared as new.

## Step 1: write the request

```bash
provider fleet storage request \
  --mount_path=/home --filesystem_uuid=<uuid> --filesystem_type=ext4 \
  --former-writers-stopped --no-previous-owner-state \
  --evidence="checked that no other process or host writes this state directory"
```

`--evidence` says what you checked. It is kept in the request files and is limited to 8192 bytes.

The command creates `fleet-custody` and each journal directory with mode 0700. It writes one former-writer fence and one request per journal, and never enrolls anything. It refuses a journal directory that already holds files, and it never changes the mode of a directory that already exists.

It prints a `{"path","sha256"}` reference to the request on stdout, and the next command with that exact path and digest on stderr.

## Step 2: plan

```bash
provider fleet storage plan --request=<path> --request-sha256=sha256:<digest>
```

The plan checks the request against the machine. It refuses facts that differ from the kernel's for that mount point, a directory that is not private, a directory that is not empty, leftover custody metadata, a filesystem that is full or read-only, and any owner or capacity other than each journal's fixed format. It changes nothing in the journal directories.

Plan runs every read-only input check apply runs, for both journals, before either journal is enrolled. An input that apply would refuse is refused here instead. The physical work of apply is not part of this check, so a failure inside the shared apply can leave one journal partly prepared. Running the same apply again continues from the same plan. Repeating the plan command returns the same retained plan.

It prints a reference to the plan and the apply command.

## Step 3: apply

```bash
provider fleet storage apply --plan=<path> --plan-sha256=sha256:<digest>
```

Each journal goes through its own control journal, with every step synced and read back. The combined declaration is written only after both journals are complete, and the command reads it back through the same admission a fleet write uses before it reports success.

The result carries `declaration.path` and `declaration.sha256`. These are the values of `--durable-volumes` and `--durable-volumes-sha256` on every later `register`, `publish`, `bind` and `revoke`:

```bash
provider fleet register ... --durable-volumes=<declaration path> --durable-volumes-sha256=sha256:<digest>
```

If apply is interrupted, or its output is lost, run the same command again. It continues from the same plan and returns the same declaration.

## Both journals are checked before either one is prepared

A prepared journal cannot be prepared a second time. A refusal that arrived after the first journal was ready would leave the operator with one journal enrolled and no way back. The input checks below run for both journals before either one is enrolled, so a refused input leaves nothing prepared. A physical failure inside the shared apply can still stop after the first journal, and running the same apply again continues from the same plan.

- Both former-writer fences are read and validated before either journal is written. Each fence must name its own root and purpose, record that the former writers stopped, record no previous owner state and carry what you checked.
- A fence over 64 KiB is refused here. The shared apply reads the fence under that bound, so a larger one would be refused inside the second journal, after the first was enrolled.
- Both plans are authenticated against their requests, and both directories are compared with the identities their plans recorded, before either journal moves.
- Both reserves are checked against the floors, so a zero or low reserve is refused up front. The shared loader would otherwise reject it inside the second journal.
- A request may name only the custody paths the request command writes. A request that named the combined declaration or the other journal's file would plan cleanly and then fail after the first journal was prepared, so it is refused here.
- A journal directory has to be empty, or hold only what this plan's control journal records. A file that appeared after planning is refused before either journal is enrolled.
- The combined declaration file is checked against the two declarations the applies retained. A file that this command could not have written is refused before either journal is enrolled.

## What each refusal means

Every refusal starts with a `✗` line on stderr and exits 1. A refusal that joins several causes can add lines after the first. The list below covers the ones an operator meets. The exact text of every message is in [Log Message Reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference#fleet-storage).

| Message names | What it means | What to do |
| --- | --- | --- |
| `needs both --former-writers-stopped and --no-previous-owner-state` | One of the two statements is missing. | Give both. Only you can make them. |
| `--evidence must say what you checked` | `--evidence` is empty or over 8192 bytes. | Say what you checked, in one short sentence. |
| `is not below --mount_path` | The state directory and the mount point describe different filesystems. | Pass the mount point that holds the state directory, or set `URNETWORK_STATE_DIR` below it. On macOS use the path below `/System/Volumes/Data`. |
| `must already exist as a real directory` | The state directory is absent, a link, or not a directory. | `mkdir -m 700` it, or point `URNETWORK_STATE_DIR` at the real directory. |
| `must be a private directory` | A directory's mode is not 0700. | `chmod 700` it. The command never changes a mode. |
| `already holds files, so it can't be prepared as new` | One of the journal directories is in use. | Use the state directory that holds that journal, or prepare a new one for a fleet that has none. |
| `a request already exists` | Step 1 already ran in this state directory. | Use the request it wrote, or remove `fleet-custody` before any apply and start again. |
| `already exists with other contents` | A published name holds different bytes. | Nothing is replaced. Remove `fleet-custody` before any apply and start again. |
| `reserves <n> bytes and <n> inodes, below the fleet floors` | The request asks for less room than a mainnet write admits, including a zero reserve. | Use the request this command wrote, which carries 128 MiB and 16,384 inodes. |
| `former-writer fence ... at most 65536` | The fence file is larger than the bound the shared apply reads it under. | Restore the fence the request wrote. |
| `former-writer fence ... must name this root and purpose` | The fence no longer matches the directory it fences, or lost its statement or evidence. | Restore it from the request. |
| `the request for <root> names <path>, where the request command writes <path>` | The request names a custody path outside the fixed set. | Use the request this command wrote. |
| `is not empty and ... records no progress from this plan` | A file appeared in a journal directory after planning. | Remove the file. A directory that already holds a journal cannot be prepared as new at all. |
| `already exists and ... records no progress from this plan` | A marker, lease or per-journal declaration appeared after planning. | Remove the file. |
| `changed since it was planned` | A directory was replaced, or its mode changed, after planning. | If only the mode changed, `chmod 700` it. Otherwise prepare a new state directory, since a replaced directory cannot be put back. |
| `was planned and can't be observed now` | A planned directory is gone. | Start again in a new state directory. |
| `bytes differ from the accepted sha256: digest` | The file named on the command line is not the one the previous step printed. | Pass the path and digest exactly as printed. |
| `names no request` | The plan file is not a plan this command produced. | Pass the plan path and digest from `plan`. |
| `a combined declaration is only written after both roots are prepared, and no apply has run yet` | A file sits at the declaration path with nothing behind it. | Remove only that file and repeat the command. |
| `a combined declaration is only written after both roots are prepared. An apply has already run` | The same, after an apply started. | If you removed nothing, remove only the declaration file. Keep the journals. |
| `requires the qualified Linux or macOS physical-custody profile` | This build runs on another platform. | Run the steps on Linux or macOS. |

## Afterwards

Keep the state directory and everything in `fleet-custody`, and use the same `URNETWORK_STATE_DIR` on every fleet write. Never restore any of it from a backup: an older copy is refused, or it rolls a journal back.

Once apply has run, remove nothing. The journals cannot be prepared a second time, and a plan never runs again over a journal in use. On macOS, do not browse these directories in Finder.

The journals and the declaration are described in [Preparing storage for mainnet writes](https://github.com/full-bars/sn/blob/main/miner/FLEET-MAINNET-RUNTIME.md#preparing-storage-for-mainnet-writes) and [Durable volumes for fleet writes](https://github.com/full-bars/sn/wiki/Bittensor-Fleet#durable-volumes-for-fleet-writes).
