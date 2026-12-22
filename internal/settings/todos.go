package settings

// TodosEmail is whether reminders about an organisation's pages may leave by email (docs/design/milestones/todo-reminders.md,
// section 4): it is read for the tenant of the page's space, and for the site when a to-do has no page or is on a personal
// home. When it is off a to-do keeps its email choice, and nothing is sent.
const TodosEmail = "todos.email"
