import { createContext, type ReactNode, useCallback, useContext, useEffect, useState } from "react"
import en from "./locales/en"
import pl from "./locales/pl"
import zh from "./locales/zh"

type TranslationKeys = keyof typeof en
type Translations = Record<TranslationKeys, string>

// Every language the UI speaks, keyed by its BCP 47 code, with its name
// as written in that language. Adding a language: a file in ./locales
// and an entry here. Detection, the language picker and the site's
// default language all follow this list.
const languages = {
  en: { name: "English", messages: en },
  zh: { name: "中文", messages: zh },
  pl: { name: "Polski", messages: pl },
} satisfies Record<string, { name: string; messages: Translations }>

type Locale = keyof typeof languages

export const localeOptions = Object.entries(languages).map(([code, l]) => ({ code: code as Locale, name: l.name }))

export function isLocale(v: unknown): v is Locale {
  return typeof v === "string" && Object.hasOwn(languages, v)
}

// The first of the browser's preferred languages the UI speaks, by its
// primary subtag (zh-TW → zh, pl-PL → pl); English if none.
function detectLocale(): Locale {
  const preferred = navigator.languages?.length ? navigator.languages : [navigator.language]
  for (const tag of preferred) {
    const primary = tag?.toLowerCase().split("-")[0]
    if (isLocale(primary)) return primary
  }
  return "en"
}

interface I18nContextType {
  locale: Locale
  /** The visitor's own choice: remembered, and wins over the site's default. */
  setLocale: (locale: Locale) => void
  /** The site's default language, or undefined for none: followed until the visitor picks one. */
  setSiteDefault: (locale: Locale | undefined) => void
  t: (key: TranslationKeys, params?: Record<string, string | number>) => string
}

const I18nContext = createContext<I18nContextType | null>(null)

// The visitor's own choice, and apart from it the site's default as last
// seen, so a later change of the default reaches visitors who never chose
// (and the page starts in it rather than switching once /config answers).
const STORAGE_KEY = "keygate_lang"
const SITE_DEFAULT_KEY = "keygate_site_locale"

// Before, keygate_locale held the visitor's choice and the site default
// alike, which cannot be told apart, and the portal has no picker to
// undo it: it is dropped, and a choice made in Settings is made again.
localStorage.removeItem("keygate_locale")

function chosenLocale(): Locale | undefined {
  const saved = localStorage.getItem(STORAGE_KEY)
  return isLocale(saved) ? saved : undefined
}

function siteOrBrowserLocale(): Locale {
  const site = localStorage.getItem(SITE_DEFAULT_KEY)
  return isLocale(site) ? site : detectLocale()
}

export function I18nProvider({ children }: { children: ReactNode }) {
  const [locale, setLocaleState] = useState<Locale>(() => chosenLocale() ?? siteOrBrowserLocale())

  const setLocale = useCallback((l: Locale) => {
    setLocaleState(l)
    localStorage.setItem(STORAGE_KEY, l)
  }, [])

  const setSiteDefault = useCallback((l: Locale | undefined) => {
    if (l) localStorage.setItem(SITE_DEFAULT_KEY, l)
    else localStorage.removeItem(SITE_DEFAULT_KEY)
    if (!chosenLocale()) setLocaleState(siteOrBrowserLocale())
  }, [])

  useEffect(() => {
    document.documentElement.lang = locale
  }, [locale])

  const t = useCallback(
    (key: TranslationKeys, params?: Record<string, string | number>): string => {
      let text: string = languages[locale].messages[key] || en[key] || key
      if (params) {
        for (const [k, v] of Object.entries(params)) {
          text = text.replaceAll(`{${k}}`, String(v))
        }
      }
      return text
    },
    [locale],
  )

  return <I18nContext.Provider value={{ locale, setLocale, setSiteDefault, t }}>{children}</I18nContext.Provider>
}

// A component that only needs a label — the toast's close button —
// must not be able to take the whole tree down by sitting outside the
// provider. useI18n still throws, because a page rendering text in the
// wrong place is a bug worth seeing; this one falls back to English.
// A crash in a provider is uncatchable by the ErrorBoundary below it,
// and leaves a page that looks fine and answers no clicks.
const fallbackI18n: I18nContextType = {
  locale: "en",
  setLocale: () => {},
  setSiteDefault: () => {},
  t: (key, params) => {
    let text: string = en[key] || key
    if (params) for (const [k, v] of Object.entries(params)) text = text.replaceAll(`{${k}}`, String(v))
    return text
  },
}

export function useI18nOptional() {
  return useContext(I18nContext) ?? fallbackI18n
}

export function useI18n() {
  const ctx = useContext(I18nContext)
  if (!ctx) throw new Error("useI18n must be used within I18nProvider")
  return ctx
}

export type { Locale, TranslationKeys }
