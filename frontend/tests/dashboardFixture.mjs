import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { build } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { chromium } from 'playwright'

const root = fileURLToPath(new URL('../', import.meta.url))
const entry = 'virtual:admin-console'
export async function dashboardFixture(app) {
  const result = await build({
    configFile: false,
    root,
    logLevel: 'silent',
    plugins: [
      react(),
      tailwindcss(),
      {
        name: 'admin-console-fixture',
        enforce: 'pre',
        resolveId(id) {
          if (id === entry) return '\0' + entry
        },
        load(id) {
          if (id !== '\0' + entry) return
          const src = (f) => JSON.stringify(path.join(root, 'src', f))
          return `import React from 'react';import {createRoot} from 'react-dom/client';
          import i18n from 'i18next';import {initReactI18next} from 'react-i18next';
          import ${src('index.css')};
          const lang=document.documentElement.lang; i18n.use(initReactI18next).init({resources:{[lang]:{translation:window.labels||{}}},lng:lang});
          ${app(src)}`
        },
      },
    ],
    resolve: { alias: { '@': path.join(root, 'src') } },
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false,
      minify: false,
      rolldownOptions: { input: entry },
      lib: { entry, formats: ['iife'], name: 'AdminFixture' },
    },
  })
  const bundle = Array.isArray(result) ? result[0] : result
  const script = bundle.output.find((v) => v.type === 'chunk').code
  const css = bundle.output
    .filter((v) => v.type === 'asset' && v.fileName.endsWith('.css'))
    .map((v) => v.source)
    .join('\n')
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.CHROMIUM_PATH || undefined,
  })
  return { script, css, browser }
}
