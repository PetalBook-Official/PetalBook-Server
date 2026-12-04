import { useId, useState } from 'react'
import { toast } from 'sonner'
import { ApiError } from '@/api/client'
import { useDeleteRole } from '@/api/roles'
import type { CustomRole } from '@/api/types'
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
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { tr } from '@/i18n/roles'
import { roleError } from './useRolesAccess'

// Deleting a role is asked about, with how many hold it. A space role that members or groups of spaces hold needs the
// built-in role they get instead (viewer or editor), chosen before the button works; the server rewrites them in the same
// step. (If the role was taken up since the list was read, the server says so with the numbers, and the choice appears.)
export function DeleteRoleDialog({
  tenant,
  role,
  onClose,
  onDeleted,
}: {
  tenant: string
  role: CustomRole
  onClose: () => void
  onDeleted?: () => void
}) {
  const del = useDeleteRole(tenant)
  const [error, setError] = useState('')
  const [use, setUse] = useState<{ people: number; groups: number; spaces: number }>({
    people: role.people,
    groups: role.groups,
    spaces: role.spaces ?? 0,
  })
  const [replace, setReplace] = useState<'' | 'viewer' | 'editor'>('')
  const selectId = useId()
  const space = role.scope === 'space'
  const held = space && use.people + use.groups > 0
  const run = async () => {
    if (del.isPending || (held && replace === '')) return
    setError('')
    try {
      await del.mutateAsync({ id: role.id, replaceWith: held ? (replace as 'viewer' | 'editor') : undefined })
      toast.success(tr.del.deleted(role.name))
      onClose()
      onDeleted?.()
    } catch (e) {
      if (e instanceof ApiError && e.code === 'role_in_use') {
        const b = e.body as { members?: number; groups?: number; spaces?: number } | undefined
        setUse({ people: b?.members ?? 0, groups: b?.groups ?? 0, spaces: b?.spaces ?? 0 })
      } else setError(roleError(e))
    }
  }
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="sm:max-w-md" data-slot="delete-role">
        <DialogHeader>
          <DialogTitle className="[overflow-wrap:anywhere]">{tr.del.title(role.name)}</DialogTitle>
          <DialogDescription>
            {held ? tr.del.spaceHelp(use.people, use.groups, use.spaces) : tr.del.help(use.people, use.groups)}
          </DialogDescription>
        </DialogHeader>
        {held && (
          <div className="grid grid-cols-1 gap-1.5">
            <Label htmlFor={selectId}>{tr.del.replaceLabel}</Label>
            <NativeSelect
              id={selectId}
              className="h-10"
              value={replace}
              required
              onChange={(e) => setReplace(e.target.value as typeof replace)}
            >
              <option value="" disabled>
                {tr.subject.pick}
              </option>
              <option value="viewer">{tr.del.replaceViewer}</option>
              <option value="editor">{tr.del.replaceEditor}</option>
            </NativeSelect>
            <p className="text-xs text-muted-foreground">{tr.del.replaceHelp}</p>
          </div>
        )}
        <FormMessage>{error}</FormMessage>
        <DialogFooter>
          <Button type="button" variant="outline" className="h-10" onClick={onClose}>
            {tr.del.cancel}
          </Button>
          <Button
            type="button"
            variant="destructive"
            className="h-10"
            disabled={del.isPending || (held && replace === '')}
            onClick={() => void run()}
          >
            {del.isPending && <Spinner />}
            {del.isPending ? tr.del.deleting : tr.del.confirm}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
