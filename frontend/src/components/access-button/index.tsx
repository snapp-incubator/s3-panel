import { useQueryClient } from '@tanstack/react-query'
import { UserRound, UserRoundPlus } from 'lucide-react'
import { useEffect, useRef } from 'react'

import ManageAccessLink from '@/components/manage-access-link'
import { Button } from '@/components/shadcn/button'
import usePanelSession from '@/hooks/usePanelSession'
import { t } from '@/i18n'
import { useAccessWindow } from '@/lib/accessWindow'
import { cn } from '@/lib/utils'

interface AccessButtonProps {
  /** The bucket's IAM resource ID, as the bucket list reports it. */
  resourceId?: string
  /** What the signed-in person holds on the bucket. */
  permissions?: string[]
  className?: string
  'data-test'?: string
}

/** Everything the panel shows from IAM about who may use a bucket. */
const ACCESS_QUERIES = ['iam-buckets', 'iam-bucket-access', 'bucket-detail']

/**
 * "Grant access" for somebody who owns the bucket and "Your access" for anybody else:
 * opens the console's access window under the button.
 *
 * Where the window is not there it is the link to the bucket's page in the IAM
 * console instead. So it is while an admin acts as a debug user: the window
 * would act as the admin, who is the one signed in to IAM.
 */
export default function AccessButton({
  resourceId,
  permissions,
  className,
  'data-test': dataTest
}: AccessButtonProps) {
  const accessWindow = useAccessWindow()
  const isActing = usePanelSession(state => !!state.session?.act_as)
  const queryClient = useQueryClient()
  const opened = useRef(false)

  // The window belongs to this button: it goes when the button's page does.
  useEffect(
    () => () => {
      if (opened.current) window.SnappCloudAccess?.close()
    },
    []
  )

  if (!accessWindow || !resourceId || isActing) {
    return (
      <ManageAccessLink
        resourceId={resourceId}
        className={className}
        data-test={dataTest}
      />
    )
  }

  const isOwner = !!permissions?.includes('owner')
  const Icon = isOwner ? UserRoundPlus : UserRound

  const open = (anchor: HTMLElement) => {
    opened.current = true
    accessWindow.open({
      resource: resourceId,
      anchor,
      mode: isOwner ? 'share' : 'own',
      noun: t('access_noun_bucket'),
      // `write` does not include `read` in IAM, so the level asks for both.
      levels: [
        {
          label: t('access_level_read'),
          permissions: ['read'],
          can: t('access_level_read_can')
        },
        {
          label: t('access_level_write'),
          permissions: ['read', 'write'],
          can: t('access_level_write_can')
        }
      ],
      removalNote: t('access_removal_note'),
      onChange: () => {
        for (const key of ACCESS_QUERIES) {
          queryClient.invalidateQueries({ queryKey: [key] })
        }
      }
    })
  }

  return (
    <Button
      variant="ghost"
      size="sm"
      className={cn('shrink-0 gap-1 text-muted-foreground', className)}
      title={t(isOwner ? 'grant_access_hint' : 'your_access_hint')}
      aria-haspopup="dialog"
      onClick={event => open(event.currentTarget)}
      data-test={dataTest ?? 'access-button'}
    >
      <Icon aria-hidden="true" className="size-3.5" />
      {t(isOwner ? 'grant_access' : 'your_access')}
    </Button>
  )
}
