const iconHref = `${import.meta.env.BASE_URL}uptimemesh-icon-64.png`
const fallbackHref = `${import.meta.env.BASE_URL}favicon.ico`
const iconSize = 64
let iconImage: HTMLImageElement | undefined
let iconLoad: Promise<HTMLImageElement> | undefined
let renderVersion = 0
let appliedKey: string | null = null
const badgeDataUrlCache = new Map<string, string>()

function loadIcon(): Promise<HTMLImageElement> {
  if (iconImage?.complete) return Promise.resolve(iconImage)
  if (iconLoad) return iconLoad

  iconLoad = new Promise((resolve, reject) => {
    const image = new Image()
    image.onload = () => {
      iconImage = image
      resolve(image)
    }
    image.onerror = reject
    image.src = iconHref
  })
  return iconLoad
}

function iconLink(): HTMLLinkElement {
  let link = document.querySelector<HTMLLinkElement>('link[rel~="icon"]')
  if (!link) {
    link = document.createElement('link')
    link.rel = 'icon'
    document.head.append(link)
  }
  return link
}

export async function setFaviconAlertCount(count: number): Promise<void> {
  const label = count <= 0 ? '0' : count > 99 ? '99+' : String(count)
  if (label === appliedKey) return

  const version = ++renderVersion
  const link = iconLink()
  if (count <= 0) {
    appliedKey = '0'
    link.type = 'image/x-icon'
    link.href = fallbackHref
    return
  }

  const cached = badgeDataUrlCache.get(label)
  if (cached) {
    appliedKey = label
    link.type = 'image/png'
    link.href = cached
    return
  }

  try {
    const image = await loadIcon()
    if (version !== renderVersion) return
    const canvas = document.createElement('canvas')
    canvas.width = iconSize
    canvas.height = iconSize
    const context = canvas.getContext('2d')
    if (!context) return

    context.drawImage(image, 0, 0, iconSize, iconSize)
    const badgeWidth = iconSize - 4
    const badgeHeight = 40
    const x = (iconSize - badgeWidth) / 2
    const y = iconSize - badgeHeight
    context.beginPath()
    context.roundRect(x, y, badgeWidth, badgeHeight, badgeHeight / 2)
    context.fillStyle = '#e53935'
    context.fill()
    context.fillStyle = '#ffffff'
    context.font = 'bold 32px Arial, sans-serif'
    context.textAlign = 'center'
    context.textBaseline = 'middle'
    context.fillText(label, iconSize / 2, y + badgeHeight / 2 + 0.5)
    const dataUrl = canvas.toDataURL('image/png')
    badgeDataUrlCache.set(label, dataUrl)
    appliedKey = label
    link.type = 'image/png'
    link.href = dataUrl
  } catch {
    if (version === renderVersion) {
      appliedKey = '0'
      link.href = fallbackHref
      link.type = 'image/x-icon'
    }
  }
}
