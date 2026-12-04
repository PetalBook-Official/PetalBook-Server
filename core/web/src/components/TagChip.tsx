import { createContext, useContext, type CSSProperties, type ReactNode } from 'react'
import { cn } from 'cn'
import { useTagColors } from '@/api/hooks'
import type { TagColor } from '@/api/types'
import { tagColorClass, tagColorStyle } from '@/lib/tagColors'

// The classes of a tag drawn as a pill: tinted with its colour when it has one
// (see the `tag-*` rules at the end of index.css), a quiet outline when not.
// Exported so a link that is a tag (the sidebar's) can wear the same look.
export function tagPillClass(color: TagColor | undefined, extra?: string) {
  const cls = tagColorClass(color)
  return cn(
    'inline-flex max-w-full items-center gap-1 rounded-full px-2 py-0.5 text-xs leading-tight',
    cls || 'border bg-secondary/60 text-secondary-foreground',
    extra,
  )
}

// The inline style a custom colour needs next to tagPillClass (its hue); none for presets.
export const tagPillStyle = tagColorStyle

// The colours of the tags, read once for everything below (a space's pages: SpaceGate), so that a list of hundreds of
// chips makes one subscription to the tags listing, not one per chip. A chip outside it asks for itself.
const Colors = createContext<ReadonlyMap<string, TagColor> | null>(null)

export function TagColorsScope({ children }: { children: ReactNode }) {
  return <Colors.Provider value={useTagColors()}>{children}</Colors.Provider>
}

type TagChipProps = {
  tag: string
  color?: TagColor | null
  count?: number
  className?: string
  // Added to the colour's own style (a width the caller holds the chip to, say).
  style?: CSSProperties
  children?: ReactNode
}

// A tag as a small pill. Without `color` it looks the tag up in the space's
// colours (the same data the sidebar already loaded, so nothing extra is
// asked); pass `color` to say it yourself, or `null` to force no colour. The
// editor's tag input can adopt it as it is.
export function TagChip(props: TagChipProps) {
  const scoped = useContext(Colors)
  if (props.color !== undefined) return <TagPill {...props} color={props.color ?? undefined} />
  if (scoped) return <TagPill {...props} color={scoped.get(props.tag)} />
  return <QueriedTagChip {...props} />
}

function QueriedTagChip(props: TagChipProps) {
  const colors = useTagColors()
  return <TagPill {...props} color={colors.get(props.tag)} />
}

/** The pill itself, in the colour it is given (none for undefined): no hook, for lists that read the colours once. */
export function TagPill({
  tag,
  color,
  count,
  className,
  style,
  children,
}: Omit<TagChipProps, 'color'> & { color: TagColor | undefined }) {
  return (
    <span
      className={tagPillClass(color, className)}
      style={style ? { ...tagPillStyle(color), ...style } : tagPillStyle(color)}
      data-tag-color={color}
    >
      <span className="truncate">{tag}</span>
      {count !== undefined && <span className="tabular-nums opacity-70">{count}</span>}
      {children}
    </span>
  )
}
