// Whether the app's sidebar is open, kept for each width class apart. Below 768 px the sidebar is a drawer (it starts
// shut, and is not remembered); from 768 to 1023 px (a tablet) it starts collapsed so the page has the room; from
// 1024 px up it starts open. What a person chose at one of the two widths where it stays beside the page is kept for
// that width only: closing it on a tablet does not close it on a desktop, and the other way round. Kept in this
// browser alone, as the administration's collapsed rail is.

export type WidthClass = 'phone' | 'tablet' | 'desktop'

export const PHONE_MAX = 767
export const TABLET_MAX = 1023

export function widthClass(width: number): WidthClass {
  return width <= PHONE_MAX ? 'phone' : width <= TABLET_MAX ? 'tablet' : 'desktop'
}

const KEY = { tablet: 'pb.sidebar.tablet', desktop: 'pb.sidebar.desktop' } as const

/** What a width class does without a choice of the person's. */
export const defaultOpen = (cls: WidthClass): boolean => cls === 'desktop'

/** Whether the sidebar is open at a width class: the person's choice there, else the class's default. */
export function sidebarOpenAt(cls: WidthClass, storage: Pick<Storage, 'getItem'> | null = browserStorage()): boolean {
  if (cls === 'phone') return false
  try {
    const saved = storage?.getItem(KEY[cls])
    if (saved === '1' || saved === '0') return saved === '1'
  } catch {
    // Not readable: the default decides.
  }
  return defaultOpen(cls)
}

/** Keeps the person's choice for a width class (a phone's drawer is not kept). */
export function rememberSidebar(
  cls: WidthClass,
  open: boolean,
  storage: Pick<Storage, 'setItem'> | null = browserStorage(),
): void {
  if (cls === 'phone') return
  try {
    storage?.setItem(KEY[cls], open ? '1' : '0')
  } catch {
    // The choice holds until the page is closed.
  }
}

function browserStorage(): Storage | null {
  try {
    return typeof localStorage === 'undefined' ? null : localStorage
  } catch {
    return null
  }
}
