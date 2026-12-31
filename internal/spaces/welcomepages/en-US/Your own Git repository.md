---
id: 6HFGX27QZX
title: Your own Git repository
created: 2026-12-17
---
This page explains how to sync a space with a Git repository of your own, and what syncing means.

## What sync means

By default a space's Git repository lives only on the server. A space can instead follow a remote repository (on GitHub, GitLab, Gitea or your own Git server). The remote branch is then the truth: each change you make is pushed to it first, and the server fetches updates from it on a timer, usually within a minute, so what you push from elsewhere shows up here.

That keeps a copy of your writing in your own hands. Your administrators may also require a space to follow a repository of your own.

## The steps

1. Get a repository ready, empty if you can. If the space already has pages and the remote has content of its own, the two cannot be joined: make a new space and connect that one.
2. If the administrators have set up GitHub, GitLab or Gitea, connect your account under Settings → Connected accounts. When you make a new space, choose that platform under "Where it is stored", and PetalBook can make the repository for you.
3. For any other Git address, go to Settings → Sync and fill in "Repository address" and "Branch". Under "Connect with" choose "SSH deploy key" or "HTTPS token". For SSH, press "Generate deploy key" and add the public key to the repository's deploy keys with write access allowed. For a token, give it read and write access to this one repository.
4. Press "Connect". PetalBook checks it can reach the repository and then does the first sync. When the state says "OK", you are done.

## Sync status

Settings → Sync shows the state: "OK", "Unreachable", "Paused" or "Problem". While the remote is unreachable, your changes are kept as drafts on the server and written when it is back. If someone rewrites the remote's history, the space pauses, and you can choose "Accept the remote’s history". "Disconnect" returns the space to living only on the server, and touches nothing on the remote.

## Try it

- [ ] Open Settings → Sync and see the current state.
- [ ] Read the notes under "Connect with" on SSH deploy keys and HTTPS tokens.
- [ ] When you want to connect, make an empty repository on your platform, then come back and fill in its address.

Next: [API and third-party apps](API%20and%20third-party%20apps.md "6HFGX3RG90")
