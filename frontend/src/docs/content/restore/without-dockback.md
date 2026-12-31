# Restore without DockBack (offline tool)

The whole point of a backup is that it survives the tool that made it. DockBack backups are deliberately built so that, in the worst case — DockBack is gone, the server is gone, all you have left is a `.dback` file and your encryption key — you can still get your data back. This page is that path.

You do **not** need DockBack, Docker, or a Go toolchain. You need three things:

1. The **`.dback`** archive **and the manifest stored beside it**: `<archive>.dback.manifest.json`, or `<archive>.dback.manifest.json.enc` when manifests are sealed. The manifest is required for every backup made by a current DockBack, because it holds the archive's own key (see the table below).
2. Your **64-hex master key** (`DOCKBACK_ENCRYPTION_KEY` — the one on your recovery sheet).
3. A machine with **Python 3**.

## What each kind of backup needs

Copy the **whole folder** off the destination, not only the `.dback` files. What the script needs depends on how the backup was made:

| Backup | Files | Keys |
| --- | --- | --- |
| A container or volume backup (current) | the `.dback` **and** its `.manifest.json` (plus `.manifest.json.sig`), or its sealed `.manifest.json.enc` | master key |
| The same, in write-only mode | the `.dback` **and** its manifest, readable or sealed | the write-only private key; **and** the master key if the manifest is the sealed `.enc` form |
| An incremental backup | all of the above for it **and for every earlier generation** it is built on | as for its mode |
| A backup from before per-backup keys existed | the `.dback` alone | master key |
| A DockBack application backup (`dockback-config-*.dback`) | the file alone | master key |

Without its manifest, a current backup cannot be opened: the archive is encrypted with a key of its own, and the only copy of that key outside the archive is in the manifest. The script says so when it finds no manifest beside an archive.

## Get the recovery script

`dockback-recover.py` is a single, dependency-free Python script. Get it either way:

- **From your running DockBack** — open the **encryption-key recovery** dialog (the "Back up your encryption key" panel) and click **Download dockback-recover.py**. The dialog also shows its **SHA-256**, and that same fingerprint is printed on your **recovery sheet**, so the sheet is a complete recovery kit.
- **From the release page** — every DockBack release attaches `dockback-recover.py` as an asset. The recovery sheet includes the exact URL and its SHA-256.

Verify what you downloaded matches the fingerprint on your sheet:

```bash
sha256sum dockback-recover.py
```

## Recover an archive

```bash
python3 dockback-recover.py \
  --key <your 64-hex key> \
  --in backup.dback \
  --manifest backup.dback.manifest.json \
  --verify \
  --out backup.tar
```

- `--key` takes the 64-hex key directly, or `@path` to a file that contains it (keeps the key out of your shell history).
- `--manifest` names the manifest when it is not beside the archive. Beside it, the script finds `backup.dback.manifest.json` (or `.manifest.json.enc`) by itself, so the flag can be left out. The **file** cannot be left out for a current backup: what is optional is the flag, not the manifest.
- `--verify` re-computes the archive's SHA-256 and checks it against the manifest before decrypting, so you catch a corrupt or truncated file early. With `--apply-chain` it checks every generation of the chain against its own manifest and names each file it checked, before it writes anything; a generation whose manifest records no checksum stops the run.
- `--out` is the recovered **plain tar** (defaults to `<input>.tar`).

The script prints a summary of the backup (target, image, volumes, databases), then writes the decrypted, decompressed tar. Unpack it with any tar tool:

```bash
tar -tf backup.tar                     # manifest.json, config/inspect.json, volumes.tar, db/…
tar -xf backup.tar                     # extract everything
tar -xf volumes.tar -C ./restored      # the volume data is a tar within the tar
```

## Incremental backups (chains)

A backup made with **incremental volume capture** stores only the files changed since its parent (in `volumes-delta.tar` instead of `volumes.tar`), so a single delta archive is **not** a complete restore on its own. The script tells you this in the summary and can reconstruct the whole chain for you. Put every `.dback` of the chain (baseline + deltas) in one folder and run:

```bash
dockback-recover.py --key @key.txt --in newest-delta.dback --apply-chain ./chain-folder --out ./restored
```

It walks the parent pointers to the full baseline (checking each link's cryptographic pin), decrypts every generation in order, and writes numbered tars plus an **`APPLY_ORDER.txt`** describing exactly how to extract the baseline and apply each delta over it — including which paths each delta removed. A full backup (or any backup made with the toggle off) is self-contained and needs none of this.

`--out` must be a folder that does not exist yet, or an empty one. The script writes the whole chain to a folder beside it (named like the output with `.part-` and a number) and moves it into place only when every tar and the order are complete, so the output folder either holds the whole chain or is not there. If it already holds files the script stops and changes nothing: name another folder, or move the old one away. A `.part-` folder left by a run that was killed can be deleted.

**Copy the whole folder, not only the `.dback` files.** A delta's manifest lists the paths to remove before the delta is laid over the generation before it, and the manifest lies beside the archive where anyone who can write to the destination can change it. So the script follows a chain only when every manifest in the folder is one DockBack wrote under your key: a readable `…dback.manifest.json` counts only with its signature beside it, `…dback.manifest.json.sig`, and a sealed `…dback.manifest.json.enc` only when your key opens it. If one is not, the script stops, names the file and writes nothing. Each generation can still be recovered by itself without `--apply-chain`, which removes nothing.

Each delta's paths to remove are written to a `….removed.list` file, one path after another and each ended by a NUL byte, so a file name that holds a line break stays one path. `APPLY_ORDER.txt` shows the command that reads the list as text first. A path that is absolute or climbs out of the folder being restored is left out of the list, and the script says how many were.

## How it protects you

- **Authenticated decryption.** Every 1 MiB frame is AES-256-GCM. A wrong key, a corrupt archive, or a tampered byte fails the authentication tag and the script exits non-zero **without writing partial or garbage output** — it never hands you plausible-looking wrong data.
- **Envelope and legacy backups both work.** Newer backups wrap a per-backup data key with your master key (recorded as `wrapped_key` in the manifest); the script unwraps it with your master key automatically. Older backups encrypted directly with the master key work too, with no manifest required.
- **No dependencies required.** The script prefers the `cryptography` package when it's installed (fast), and otherwise falls back to a built-in, pure-standard-library AES-256-GCM implementation, so it runs on a stock Python 3. For **zstd** archives (the default) it uses the `zstandard`/`pyzstd` module or the `zstd` command if present; for **gzip**/**xz** it uses the Python standard library. If it can't decompress zstd on that machine, it decrypts to a `.tar.zst` and prints the one command to finish (`zstd -d …` / `tar --zstd -xf …`). Every path in a command it prints is quoted for the shell, so a name someone gave an archive on the backup storage is only ever a name when you paste the command. Read a printed command before running it all the same, and prefer `--out` with a name you chose.
- **App-backups too.** The same script also recovers a DockBack **application backup** (its own control-plane database — the `dockback-config-*.dback` files): pass it to `--in` and the script detects it, unwraps its key, and writes a plain tar containing `manifest.json` + `dockback.db`. So even DockBack's own configuration is recoverable without DockBack.

> The pure-Python fallback is correct but slow on large archives. For a big recovery, install `cryptography` (`pip install cryptography`) or run it on a machine that has the `zstd` command — both make it fast.

## Keep the kit together

Store the recovery script (or its release URL + SHA-256), your recovery sheet, and your key **offline and together** — but separate from the backups themselves. That trio is everything a future you needs to recover, even if this product no longer exists.
