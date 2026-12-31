# repokeep

Backs up projects from GitHub, GitLab, Forgejo and Gitea on a schedule: code, releases with their files, and wikis.
One small program in one container, with a web page to list, add and remove projects. No database.

## Start

With a compose file of your own, this is all it needs. `config` and `data` must belong to the user in `user:`.

```yaml
services:
  repokeep:
    image: ghcr.io/mevlock/repokeep:latest
    container_name: repokeep
    init: true
    restart: unless-stopped
    user: "1000:1000"
    ports:
      - "8090:8080"
    volumes:
      - /your/dir/config:/config
      - /your/dir/data:/data
    environment:
      TZ: Europe/London
      WEB_PASSWORD: pick-one
```

The other settings are in `.env.example`. Or build it yourself from this folder:

```sh
cp .env.example .env
mkdir -p data          # data and config must belong to user 1000, or set PUID/PGID in .env
docker compose up -d --build
```

Open http://localhost:8080 and add your projects. To reach the page from other machines, set `WEB_BIND` and `WEB_PASSWORD` in `.env`. The page itself is plain http, so put it behind a proxy with https if it leaves your own network.

**Remove** only stops tracking. The saved files stay, and the project moves to the bottom of the list, with the choice to track it again or **Delete files**.

**Edit** gives a project your own name (only for showing, folders keep the real one), changes how many releases a project saves, or switches to source code only. Lowering the number deletes nothing, unless you tick the box for it.

Click a project to see what is saved: releases with their notes and files, commits, branches, tags and old versions that were kept. Files and the source code can be downloaded there.

**Activity** at the bottom of the page shows the running download with its size and speed, and the log since the start (the newest 1000 lines).

**Deleting releases or files:** open the project and then the release. Tick the files you do not want, such as those for another system, and click **Delete ticked files**, or click **Delete this whole release**. What you delete is not downloaded again, and no older release is fetched in its place. A newer release or a newer nightly still comes in with all its files. **Allow again** takes a delete back.

**Skipping files by name:** to never download some release files, such as those for another system, set words like `android, macos, .dmg` at the bottom of the page. They count for every project, new or not, that has no words of its own; with **Edit** a project can have its own words, or none. A file is skipped when its name contains one of them, in capitals or not. Files already saved stay. A nightly of which every file is skipped does not replace the older one.

**Categories:** type a category when you add or edit a project, and the list is grouped by it. To move several at once, tick them. To rename a category, tick its heading and move everything to the new name. Click a heading to fold it, or use the button above the list for all of them.

**How often:** every 6 hours, unless you change the default at the bottom of the page. With **Edit** a project can have its own time. The list shows when each one is next. Everything is also checked at every start.

**Sleeping disks:** a check that finds nothing new does not touch the storage folder, so the disks of a NAS stay asleep. For this, keep `config` on another disk, such as an SSD: what repokeep saw last is in `config/seen.json`. The disks do wake for something new, a start, a health check, and when you open a project's own page. Files that you delete by hand, not on the page, are only noticed by the next health check.

**Health check:** every 30 days, everything saved is read and compared with its checksums, to find files that went bad on the disk. Start one yourself at the bottom of the page. A damaged release file is renamed to `<name>.damaged` and downloaded again if the project still offers it. Damaged code is only reported: the way to repair it is to restore that folder from another copy, or to remove the project, delete its files and add it again. That last one loses old versions that the project itself no longer has.

**Other servers:** paste a project address from any public Forgejo, Gitea or GitLab site, and the site is added by itself. For private projects, or a site where everyone must sign in, add the site under **Sites** with a token first. Read access is enough; for Forgejo that is `read:repository`, plus `read:organization` and `read:user` for `owner/*`. Tokens are stored unencrypted in `config/settings.json`, so keep that file private. The site must be at the top of its address, not in a folder below it, and with https it needs a certificate the system trusts.

**Where files are stored:** set `STORAGE` in `.env` to any folder, then run `docker compose up -d` again. The page can also change the folder, but in Docker it only sees folders inside the container, so that is mostly useful without Docker.

The list is a plain text file, `config/repos.txt`; see `config/repos.example.txt`.

| To | Run |
| --- | --- |
| see the state of all backups | `docker exec repokeep repokeep status` |
| check now | `docker kill -s HUP repokeep` |
| see what happened | `docker logs repokeep` |

## Try it on Windows without Docker

Needs [Go](https://go.dev/dl/) and [Git](https://git-scm.com/). Double-click `run-local.cmd`, then open http://localhost:8080. It keeps everything in the `local` folder; close its window to stop it.

## What it saves

```
data/github.com/owner/project/
  repo.git/                 all branches and tags, Git LFS files too
  wiki.git/                 with the wiki option
  releases/<tag>/           release.json (the notes), checksums.json and files/
  status.json
```

Nothing is removed from a backup when it disappears from the other side:

- A deleted or rewritten branch or tag stays in `repo.git` under `refs/kept/<time>/`.
- Deleted releases stay. When a release file is replaced under the same name, the version before it stays as `<name>.previous`.
- When the title or notes of a full release are edited, the old ones stay in its `notes/` folder and are shown under the release on the page.
- The one exception is nightly builds: only the newest is kept, unless the project is set to save all releases. An older one is deleted once the new one is complete.
- Deleted projects stay, and show an error in `status`.

Only the newest release of each project is fetched, plus its newest nightly build if it has them, because all of them can be very large. Change it with `RELEASES`, or per project with `releases=`.

## Restore

```sh
git clone data/github.com/owner/project/repo.git
git -C data/github.com/owner/project/repo.git for-each-ref refs/kept   # old branches and tags
```

## Not saved

Issues, pull/merge requests, packages and CI settings. Release files on a private GitLab project that are plain uploads may refuse a token; those show as an error.
