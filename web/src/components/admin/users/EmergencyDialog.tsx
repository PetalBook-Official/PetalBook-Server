import { useEffect, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { adminApi } from '@/api/admin'
import { ApiError } from '@/api/client'
import { keys } from '@/api/hooks'
import { manageApi } from '@/api/manage'
import type { ConfirmResult, EmergencyPlanLine, OrgMember } from '@/api/types'
import { FormMessage } from '@/components/auth/Field'
import { Spinner } from '@/components/common'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { useInScope } from '@/lib/scopedClient'
import { tc } from '@/i18n/console'

// Designating an emergency account, or releasing one (docs/api.md, "Emergency accounts"): the confirmation of
// set_emergency is asked first, and what it says is shown (who, how many the organization has, what would refuse it);
// then the change is made with its token. The membership is changed, never the account.
export function EmergencyDialog({
  tenant,
  member,
  on,
  onClose,
}: {
  tenant: string
  member: OrgMember
  // What the person becomes: an emergency account (true), or released (false).
  on: boolean
  onClose: () => void
}) {
  const td = tc.members.emergencyDialog
  const qc = useQueryClient()
  const inScope = useInScope()
  const [asked, setAsked] = useState<{ plan: ConfirmResult; line: EmergencyPlanLine } | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    let live = true
    inScope(() => manageApi.confirm({ action: 'set_emergency', tenant, users: [member.userId], emergency: on }))
      .then((plan) => {
        if (live) setAsked({ plan, line: plan.plan[0] as unknown as EmergencyPlanLine })
      })
      .catch((e: unknown) => live && setError(e instanceof ApiError ? e.message : td.loadFailed))
    return () => {
      live = false
    }
    // asked once, when the dialog opens
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const blockers = asked?.plan.blockers ?? []
  const confirm = async () => {
    if (!asked || busy || blockers.length > 0) return
    setBusy(true)
    setError('')
    try {
      await inScope(() =>
        adminApi.setOrgMemberEmergency(tenant, member.userId, { emergency: on, confirm: asked.plan.confirm }),
      )
      toast.success(on ? td.made(member.name) : td.released(member.name))
      void qc.invalidateQueries({ queryKey: keys.users })
      onClose()
    } catch (e) {
      setError(e instanceof ApiError ? e.message : tc.members.changeFailed)
      setBusy(false)
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && !busy && onClose()}>
      <DialogContent className="sm:max-w-md" data-slot="emergency-dialog">
        <DialogHeader>
          <DialogTitle className="break-words">
            {on ? td.makeTitle(member.name) : td.releaseTitle(member.name)}
          </DialogTitle>
          <DialogDescription>{on ? td.makeHelp : td.releaseHelp}</DialogDescription>
        </DialogHeader>
        {!asked && !error && <Spinner />}
        {asked && (
          <div className="flex min-w-0 flex-col gap-2 text-sm">
            <p>{td.count(asked.line.count)}</p>
            {!on && asked.line.ssoOnly && <p className="text-muted-foreground">{td.ssoOnly}</p>}
            {blockers.map((b, i) => {
              const reason = (b as { reason?: string }).reason ?? ''
              return (
                <p key={i} role="alert" className="text-destructive">
                  {td.blockers[reason] ?? reason}
                </p>
              )
            })}
          </div>
        )}
        <FormMessage>{error}</FormMessage>
        <DialogFooter>
          <Button type="button" variant="outline" className="h-11 sm:h-10" disabled={busy} onClick={onClose}>
            {tc.members.cancel}
          </Button>
          <Button
            type="button"
            variant={on ? 'default' : 'destructive'}
            className="h-11 sm:h-10"
            disabled={!asked || busy || blockers.length > 0}
            onClick={() => void confirm()}
          >
            {busy ? td.working : on ? td.confirmMake : td.confirmRelease}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
