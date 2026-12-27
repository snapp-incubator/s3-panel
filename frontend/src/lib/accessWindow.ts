import { useEffect, useState } from 'react'

/** A level of access, as the console's access window takes it. */
interface IAccessLevel {
  label: string
  /** Every permission the level needs: `write` alone cannot browse a bucket. */
  permissions: string[]
  can: string
}

interface IAccessWindowOptions {
  /** The bucket's IAM resource ID. */
  resource: string
  anchor: HTMLElement
  mode: 'share' | 'own'
  noun: string
  levels: IAccessLevel[]
  removalNote: string
  onChange: () => void
}

interface IAccessWindow {
  open: (options: IAccessWindowOptions) => void
  close: () => void
}

declare global {
  interface Window {
    /**
     * The console's access window, there once the script the backend embeds
     * (`panel.access_script`) has run. Absent when it is not configured, when it
     * failed to load, and standalone.
     */
    SnappCloudAccess?: IAccessWindow
  }
}

/**
 * The console's access window, or undefined while and whenever it is not there.
 * Its script may run after the app's own, so this looks again once the page has
 * loaded.
 */
export const useAccessWindow = (): IAccessWindow | undefined => {
  const [accessWindow, setAccessWindow] = useState(
    () => window.SnappCloudAccess
  )

  useEffect(() => {
    if (accessWindow) return

    const look = () => setAccessWindow(window.SnappCloudAccess)

    look()
    window.addEventListener('load', look)

    return () => window.removeEventListener('load', look)
  }, [accessWindow])

  return accessWindow
}
