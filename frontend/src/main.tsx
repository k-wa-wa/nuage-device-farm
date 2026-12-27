import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'

/* 書体（Nuage UI 規約: IBM Plex Sans / IBM Plex Sans JP / IBM Plex Mono） */
import '@fontsource/ibm-plex-sans/400.css'
import '@fontsource/ibm-plex-sans/500.css'
import '@fontsource/ibm-plex-sans/600.css'
import '@fontsource/ibm-plex-sans-jp/400.css'
import '@fontsource/ibm-plex-sans-jp/500.css'
import '@fontsource/ibm-plex-sans-jp/600.css'
import '@fontsource/ibm-plex-mono/400.css'
import '@fontsource/ibm-plex-mono/500.css'
/* @nuage/ui のトークン・土台・部品 */
import '@nuage/ui/styles.css'
/* アプリ固有のスタイル */
import './app.css'

import { App } from './App'

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
)
