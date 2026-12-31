---
id: 6HFGX3RG90
title: API and third-party apps
created: 2026-12-17
---
This page shows briefly how to let a script or a third-party app read and write your pages without handing over your password.

## API tokens

Go to Settings → Third-party apps and tokens and press "New token". Give it a name, choose "Read only" or "Read and write" under "Access", tick the spaces it may use, and set when it expires. A token is shown only once, so save it then.

A token can never do more than you can: it works only in the spaces you ticked, and it cannot manage members or a space's settings. If you lose it or no longer need it, press "Revoke" and it stops working at once.

## MCP and third-party apps

MCP (the Model Context Protocol) lets an app such as Claude, or another compatible client, read your pages, and change them when it has read and write access. "Connect an MCP client", on the same settings page, gives the server address and two ways to connect:

- By signing in (OAuth): add the address in the client. It opens an approval page, where you sign in and choose the spaces and the access level. No token to copy.
- With an API token: set the client to send the header Authorization: Bearer followed by the token.

Changes made through MCP are marked in the page history. If your organization has turned tokens or MCP off, what cannot be used is not shown, and nothing new can be connected.

## Try it

If your organization has turned tokens and third-party apps off and you have no old token or connected app, "Third-party apps and tokens" does not appear in Settings, and these steps do not apply.

- [ ] Open Settings → Third-party apps and tokens and read "Connect an MCP client".
- [ ] Make a "Read only" token called "Trial", look at what is shown, then "Revoke" it.

This is the last page. Back to [Welcome to PetalBook](Welcome%20to%20PetalBook.md "6HFGWTFATW").
