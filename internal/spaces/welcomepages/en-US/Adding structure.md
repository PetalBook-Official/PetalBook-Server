---
id: 6HFGWYV18X
title: Adding structure
created: 2026-12-17
---
This page shows you how to give pages fields with types, see a folder in another way with views, and start faster with templates.

## Types and properties

A type lists the fields one kind of page has. A "Task" type, for example, might have a "Status" field. Go to Settings → Types, press "New type", give it a name, then "Add a field": write the field's key, choose its kind (Text, Long text, Select, Multi-select, Date, Number, Checkbox, URL), and for Select or Multi-select write one option per line.

To give a folder a type, right-click the folder in the sidebar or in a list and choose "Set type…". Pages in that folder then have a properties panel in the editor, where you pick or fill in the values.

## Views

Open a folder or a tag and use the buttons above the list to switch the layout: "List", "Cards" and "Board", and also "Table", "Reading", "Calendar" and "Timeline" (hover over an icon to see its name). A table needs a folder with a type; Reading, Calendar and Timeline work for a folder or a tag. A board needs a folder with a type that has a Select field: the pages are split into columns by its value.

Once the layout, sort and filters are how you like them, press "New view". It becomes a tab above the list that everyone in the folder or tag can use. A view you changed but did not save is marked "Modified", and you can "Save" or "Revert" it.

## Templates

A template is a starting point for new pages. Go to Settings → Templates and press "New template", fill in the required "Template name", then write a title, tags and body. In the title and body, `{{date}}`, `{{time}}` and `{{datetime}}` are filled in with the current date and time when a page is made.

When you make a page you can choose a template. Right-click a folder and choose "Set default template…" to have new pages there start from it. Quick notes can have their own default too.

## Try it

- [ ] In Settings → Types, make a type called "Task" with a Select field: key `status`, options `todo`, `doing` and `done`, one per line.
- [ ] Make a folder called "Practice tasks", right-click it in the sidebar, choose "Set type…" and pick "Task".
- [ ] Make two pages in "Practice tasks" and give them different statuses in the properties panel.
- [ ] In "Practice tasks" switch to "Board", then press "New view" to keep it.

Next: [Capturing quickly](Capturing%20quickly.md "6HFGWZKZNR")
