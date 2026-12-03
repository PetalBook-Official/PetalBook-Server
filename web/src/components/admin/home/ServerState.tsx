import type { Dashboard } from '@/api/types'
import { tc } from '@/i18n/console'
import { formatBytes } from '@/lib/bytes'
import { absoluteTime } from '@/lib/time'

const td = tc.dashboard.server

function uptime(seconds: number): string {
  const d = Math.floor(seconds / 86_400)
  if (d > 0) return td.days(d)
  const h = Math.floor(seconds / 3600)
  return h > 0 ? td.hours(h) : td.minutes(Math.max(1, Math.floor(seconds / 60)))
}

function Fact({ label, value, slot }: { label: string; value: string; slot: string }) {
  return (
    <div data-slot="server-fact" data-fact={slot} className="min-w-0 rounded-lg border bg-card p-3">
      <dt className="text-xs break-words text-muted-foreground">{label}</dt>
      <dd className="text-sm font-medium break-words tabular-nums">{value}</dd>
    </div>
  )
}

// How the server itself is: everything here is read from its memory, so it costs nothing however many spaces there are.
export function ServerState({ data }: { data: Dashboard }) {
  const s = data.server
  if (!s) return null
  return (
    <section aria-labelledby="home-server" data-slot="home-server" className="grid min-w-0 content-start gap-3">
      <h2 id="home-server" className="text-base font-semibold">
        {td.title}
      </h2>
      <dl className="grid min-w-0 grid-cols-2 gap-3">
        <Fact slot="version" label={td.version} value={s.version} />
        <Fact slot="database" label={td.database} value={s.database} />
        <Fact slot="uptime" label={td.uptime} value={uptime(s.uptimeSeconds)} />
        <Fact slot="open" label={td.openSpaces} value={String(s.openSpaces)} />
        <Fact
          slot="memory"
          label={td.memory}
          value={td.memoryValue(formatBytes(s.memory.used), formatBytes(s.memory.budget))}
        />
        <Fact slot="restores" label={td.restores} value={td.restoresValue(s.restores.running, s.restores.waiting)} />
        <Fact
          slot="rebuilds"
          label={td.rebuilds}
          value={td.rebuildsValue(s.rebuilds.running, s.rebuilds.slots, s.rebuilds.waiting)}
        />
        {s.diskFreeBytes !== undefined && <Fact slot="disk" label={td.disk} value={formatBytes(s.diskFreeBytes)} />}
      </dl>
      <p className="text-xs text-muted-foreground">{td.started(absoluteTime(s.startedAt))}</p>
    </section>
  )
}
