// How a top bar gives up room. It has steps, 0 (everything shown) to FOLD_MAX (only what cannot be missing); each
// control says from which step it folds away. The bar takes the smallest step at which it fits, by measuring itself,
// so the choice follows what is really in it (a long title, a translation with longer words) and not a guess at the
// width of the screen.
//
// The order is the same in every bar, so a person finds the same things in the menu in every place:
//   1  the words on buttons and statuses give way to their icons, and the sort choice goes into the menu;
//   2  extra controls (the star, the links, a new folder) go into the "..." menu;
//   3  a group of switches (the views, the editing modes) becomes one button that opens the same choices;
//   4  the remaining secondary buttons (history, save a version) go into the menu, and the title keeps only its last
//      part. The primary action (icon only by now) and the bell are never folded.

export const FOLD_MAX = 4

/** The step a bar takes: the smallest one at which `fits` says yes, else the last. `fits(step)` lays the bar out at
 *  that step and says whether nothing runs over. */
export function pickFold(fits: (step: number) => boolean, max: number = FOLD_MAX): number {
  for (let step = 0; step < max; step++) if (fits(step)) return step
  return max
}

/** The names of the steps, for the places that decide in code what the menu holds. */
export const FOLD = { words: 1, sort: 1, extras: 2, create: 2, switches: 3, secondary: 4 } as const

/** Hides from step n on (class names whole, so they are found in the source). */
export const hideFrom = {
  1: 'fold-1:hidden',
  2: 'fold-2:hidden',
  3: 'fold-3:hidden',
  4: 'fold-4:hidden',
} as const

/** Hides before step n: for what shows only once the bar has folded that far (the button that opens the menu). */
export const hideBefore = {
  1: 'calm-1:hidden',
  2: 'calm-2:hidden',
  3: 'calm-3:hidden',
  4: 'calm-4:hidden',
} as const
