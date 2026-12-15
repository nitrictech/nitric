import { mdxAnnotations } from 'mdx-annotations'
import { pathToFileURL } from 'node:url'
import remarkGfm from 'remark-gfm'
import { remarkMermaid } from './remark-mermaid.mjs'

export const remarkPlugins = [
  mdxAnnotations.remark,
  remarkGfm,
  [
    remarkMermaid,
    {
      // Mermaid sizes boxes by measuring labels, so it needs the font the
      // site renders them in. The site's own font is used once it loads.
      customFontCSS: [
        {
          cssUrl: new URL(
            'node_modules/@fontsource-variable/jetbrains-mono/index.css',
            pathToFileURL(`${process.cwd()}/`),
          ),
        },
      ],
      fontEmbed: false,
      mermaidConfig: {
        theme: 'base',
        // TODO: Relocate theme config
        themeVariables: {
          background: 'white',
          primaryColor: '#F9F3FF',
          primaryBorderColor: 'var(--color-secondary-300)',
          lineColor: '#000000',
          secondaryColor: '#ffffff',
          tertiaryColor: '#0000ff',
          primaryTextColor: '#000000',
          fontSize: '16px',
          fontFamily:
            "var(--font-jetbrains-mono, 'JetBrains Mono Variable'), monospace",
        },
      },
    },
  ],
]
