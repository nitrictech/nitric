import { renderMermaid } from '@mermaid-js/mermaid-cli'
import { fromHtmlIsomorphic } from 'hast-util-from-html-isomorphic'
import puppeteer from 'puppeteer'
import { visit } from 'unist-util-visit'

/**
 * Replaces ```mermaid code blocks with inline SVG, rendered at build time
 * by the installed Mermaid through mermaid-cli.
 *
 * Each SVG gets the id `mermaid-svg-<n>`, which the `svg` MDX component uses
 * to wrap diagrams in MermaidZoom.
 *
 * @param {import('@mermaid-js/mermaid-cli').ParseMDDOptions} renderOptions
 *   Passed to mermaid-cli's `renderMermaid` for every diagram.
 */
export function remarkMermaid(renderOptions) {
  return async (tree) => {
    const diagrams = []
    visit(tree, 'code', (node, index, parent) => {
      if (node.lang === 'mermaid') diagrams.push({ node, index, parent })
    })
    if (diagrams.length === 0) return

    // Vercel builds run as root, where Chrome refuses to start sandboxed.
    const browser = await puppeteer.launch({ args: ['--no-sandbox'] })
    try {
      for (const [n, { node, index, parent }] of diagrams.entries()) {
        const { data } = await renderMermaid(browser, node.value, 'svg', {
          ...renderOptions,
          svgId: `mermaid-svg-${n}`,
        })
        const svg = fromHtmlIsomorphic(new TextDecoder().decode(data), {
          fragment: true,
        }).children.find((child) => child.type === 'element')

        parent.children[index] = {
          type: 'mermaidSvg',
          data: {
            hName: 'svg',
            hProperties: svg.properties,
            hChildren: svg.children,
          },
        }
      }
    } finally {
      await browser.close()
    }
  }
}
