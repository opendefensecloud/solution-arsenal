// Copyright 2026 BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import * as Dialog from '@radix-ui/react-dialog'
import { Maximize2, Minimize2 } from 'lucide-react'
import {
  defaultKeymap,
  history,
  historyKeymap,
  indentWithTab,
  invertedEffects,
  selectAll,
} from '@codemirror/commands'
import { yaml } from '@codemirror/lang-yaml'
import { HighlightStyle, indentOnInput, indentUnit, syntaxHighlighting } from '@codemirror/language'
import { diagnosticCount, forEachDiagnostic, linter, setDiagnosticsEffect } from '@codemirror/lint'
import {
  Compartment,
  EditorState,
  MapMode,
  StateEffect,
  StateField,
  Transaction,
  type Range,
} from '@codemirror/state'
import {
  Decoration,
  EditorView,
  ViewPlugin,
  highlightActiveLine,
  keymap,
  lineNumbers,
  placeholder as editorPlaceholder,
} from '@codemirror/view'
import { tags } from '@lezer/highlight'
import {
  parse,
  parseDocument,
  stringify,
  visit,
  YAMLParseError,
  type Document,
  type Range as YamlRange,
} from 'yaml'

function unresolvedAliasRange(doc: Document): YamlRange | undefined {
  const anchors = new Set<string>()
  let range: YamlRange | undefined
  visit(doc, {
    Value(_, node) {
      if (node.anchor) anchors.add(node.anchor)
    },
    Alias(_, node) {
      if (!anchors.has(node.source)) {
        range = node.range ?? undefined
        return visit.BREAK
      }
    },
  })
  return range
}

export function parseYaml(
  text: string
): { ok: true; value: unknown } | { ok: false; error: string } {
  try {
    return { ok: true, value: /\S/.test(text) ? parse(text) : undefined }
  } catch (e) {
    return { ok: false, error: e instanceof Error ? e.message : 'Invalid YAML' }
  }
}

export function stringifyYaml(value: unknown): string {
  return value !== undefined ? stringify(value) : ''
}

const yamlIndent = '  '
const indentGuides = ViewPlugin.define(
  (view) => ({
    decorations: buildIndentGuides(view),
    update(update) {
      if (update.docChanged || update.viewportChanged) {
        this.decorations = buildIndentGuides(update.view)
      }
    },
  }),
  { decorations: (plugin) => plugin.decorations }
)

function buildIndentGuides(view: EditorView) {
  const { doc } = view.state
  const guides: Range<Decoration>[] = []
  let lastLine = -1
  for (const { from, to } of view.visibleRanges) {
    for (let pos = from; pos <= to; ) {
      const line = doc.lineAt(pos)
      pos = line.to + 1
      if (line.from <= lastLine) continue
      lastLine = line.from
      let spaces = 0
      while (line.text.charCodeAt(spaces) === 32) spaces++
      const width = spaces - (spaces % yamlIndent.length)
      if (width > 0) {
        guides.push(
          Decoration.line({
            class: 'cm-yaml-indent-guides',
            attributes: { style: `--yaml-indent-width: ${width}ch` },
          }).range(line.from)
        )
      }
    }
  }
  return Decoration.set(guides)
}

const errorLine = Decoration.line({ class: 'cm-yaml-error-line' })
const highlightErrorLines = ViewPlugin.define(
  (view) => ({
    decorations: buildErrorLines(view.state),
    update({ state, docChanged, transactions }) {
      if (docChanged || transactions.some((tr) => tr.effects.some((e) => e.is(setDiagnosticsEffect)))) {
        this.decorations = buildErrorLines(state)
      }
    },
  }),
  { decorations: (plugin) => plugin.decorations }
)

function buildErrorLines(state: EditorState) {
  if (!diagnosticCount(state)) return Decoration.none
  const marks: Range<Decoration>[] = []
  forEachDiagnostic(state, (diagnostic, from) => {
    if (diagnostic.severity === 'error') {
      marks.push(errorLine.range(state.doc.lineAt(from).from))
    }
  })
  return Decoration.set(marks, true)
}

function hasFinalCursorRow(doc: EditorState['doc']) {
  return doc.lines > 1 && doc.line(doc.lines).length === 0
}

const restoreHiddenFinalBreak = StateEffect.define<boolean>()

function nextHiddenFinalBreak(tr: Transaction, wasHidden: boolean): boolean {
  let restored: boolean | undefined
  for (const effect of tr.effects) {
    if (effect.is(restoreHiddenFinalBreak)) restored = effect.value
  }
  if (restored !== undefined) return restored
  if (!tr.docChanged || !wasHidden) return wasHidden

  // An exact copy/paste keeps the terminator even when it replaces the whole document.
  return (
    tr.changes.mapPos(tr.startState.doc.length, -1, MapMode.TrackBefore) === tr.changes.newLength ||
    tr.newDoc.eq(tr.startState.doc)
  )
}

const hasHiddenFinalBreak = StateField.define<boolean>({
  create: ({ doc }) => hasFinalCursorRow(doc),
  update: (wasHidden, tr) => nextHiddenFinalBreak(tr, wasHidden),
  provide: (field) =>
    invertedEffects.of((tr) => {
      const previous = tr.startState.field(field)
      return nextHiddenFinalBreak(tr, previous) === previous
        ? []
        : [restoreHiddenFinalBreak.of(previous)]
    }),
})

const hiddenFinalBreak = Decoration.replace({})
const collapseFinalRow = EditorView.decorations.compute(['doc', hasHiddenFinalBreak], (state) =>
  state.field(hasHiddenFinalBreak)
    ? Decoration.set(hiddenFinalBreak.range(state.doc.length - 1, state.doc.length))
    : Decoration.none
)

const skipHiddenFinalRow = EditorState.transactionFilter.of((tr) => {
  const { main } = tr.newSelection
  // Keep the terminator in selections for copying, but never place a caret after it.
  return main.empty &&
    main.head === tr.changes.newLength &&
    nextHiddenFinalBreak(tr, tr.startState.field(hasHiddenFinalBreak))
    ? [tr, { selection: { anchor: main.head - 1 }, sequential: true }]
    : tr
})

const editorExtensions = [
  yaml(),
  lineNumbers(),
  hasHiddenFinalBreak,
  collapseFinalRow,
  skipHiddenFinalRow,
  EditorView.lineWrapping,
  indentGuides,
  syntaxHighlighting(
    HighlightStyle.define([
      { tag: tags.propertyName, color: 'var(--color-primary)', fontWeight: '600' },
      { tag: tags.string, color: 'var(--color-foreground)' },
      { tag: tags.comment, color: 'var(--color-muted-foreground)', fontStyle: 'italic' },
    ])
  ),
  EditorView.theme({
    '&': { height: '100%' },
    '&.cm-focused': { outline: 'none' },
    '.cm-scroller': { overflow: 'auto', fontFamily: 'inherit' },
    '.cm-content': {
      padding: '0.375rem 0',
      caretColor: 'var(--color-foreground)',
      '&::selection, & ::selection': {
        backgroundColor: 'var(--color-primary)',
        color: 'var(--color-primary-foreground)',
      },
    },
    '.cm-line': { padding: '0 0.625rem' },
    '.cm-yaml-indent-guides': {
      backgroundImage: `repeating-linear-gradient(to right, color-mix(in oklch, var(--color-muted-foreground) 40%, transparent) 0 1px, transparent 1px ${yamlIndent.length}ch)`,
      backgroundOrigin: 'content-box',
      backgroundRepeat: 'no-repeat',
      backgroundSize: 'var(--yaml-indent-width) 100%',
    },
    '.cm-gutters': {
      backgroundColor: 'var(--color-muted)',
      color: 'var(--color-muted-foreground)',
      borderColor: 'var(--color-border)',
    },
    '.cm-activeLine': { backgroundColor: 'color-mix(in oklch, var(--color-muted) 50%, transparent)' },
    '.cm-line.cm-yaml-error-line': {
      backgroundColor: 'color-mix(in oklch, var(--color-destructive) 15%, transparent)',
    },
    '.cm-placeholder': { color: 'var(--color-muted-foreground)' },
    '.cm-lintRange-error': {
      backgroundImage: 'none',
      textDecoration: 'underline wavy var(--color-destructive)',
    },
    '.cm-tooltip': {
      backgroundColor: 'var(--color-popover)',
      borderColor: 'var(--color-border)',
      color: 'var(--color-popover-foreground)',
    },
  }),
]

const editorHostCls =
  'w-full overflow-hidden rounded-md border border-input bg-background font-mono text-sm text-foreground focus-within:border-ring focus-within:ring-1 focus-within:ring-ring'
const iconButtonCls =
  'shrink-0 rounded-sm p-1 text-muted-foreground hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring'

export function YamlField({
  label,
  value,
  readOnly = false,
  onChange,
  error,
  placeholder = 'key: value',
}: { label: string; value: string } & (
  | { readOnly: true; onChange?: never; error?: never; placeholder?: never }
  | { readOnly?: false; onChange: (s: string) => void; error?: string; placeholder?: string }
)) {
  const [expanded, setExpanded] = useState(false)
  const [lintError, setLintError] = useState<string>()
  const labelId = useId()
  const errorId = useId()
  const keyboardHelpId = useId()
  const validationMessage = error || lintError
  const hasError = Boolean(validationMessage)
  const inlineHost = useRef<HTMLDivElement>(null)
  const view = useRef<EditorView | null>(null)
  const movedState = useRef<EditorState | null>(null)
  const onChangeRef = useRef(onChange)
  const lastValue = useRef(value)
  const [configuration] = useState(() => new Compartment())
  const modeExtensions = useMemo(() => {
    if (readOnly) {
      return [
        EditorState.readOnly.of(true),
        EditorView.editable.of(false),
        keymap.of([{ key: 'Mod-a', run: selectAll }]),
      ]
    }
    return [
      highlightActiveLine(),
      indentOnInput(),
      indentUnit.of(yamlIndent),
      highlightErrorLines,
      history(),
      keymap.of([indentWithTab, ...defaultKeymap, ...historyKeymap]),
      EditorView.updateListener.of(({ docChanged, state }) => {
        if (!docChanged) return
        const text = state.doc.toString()
        lastValue.current = text
        onChangeRef.current?.(text)
      }),
      linter(
        ({ state }) => {
          const text = state.doc.toString()
          let doc: Document | undefined
          try {
            doc = parseDocument(text, { logLevel: 'error' })
            if (doc.errors.length) throw doc.errors[0]
            doc.toJS()
          } catch (cause) {
            const message = cause instanceof Error ? cause.message.split('\n', 1)[0] : 'Invalid YAML'
            setLintError(message)
            let range: YAMLParseError['pos'] | YamlRange | undefined
            if (cause instanceof YAMLParseError) {
              range = cause.pos
            } else if (
              doc &&
              cause instanceof ReferenceError &&
              message.startsWith('Unresolved alias (')
            ) {
              range = unresolvedAliasRange(doc)
            }
            if (!range) return []

            const [start, end] = range
            // Keep EOF diagnostics on the last rendered line.
            const from = Math.min(start, text.length - 1)
            const to = Math.min(Math.max(end, from + 1), text.length)
            return [{ from, to, severity: 'error', message }]
          }
          setLintError(undefined)
          return []
        },
        { delay: 300 }
      ),
    ]
  }, [readOnly])
  const fieldExtensions = useMemo(() => {
    if (readOnly) {
      return [
        modeExtensions,
        EditorView.contentAttributes.of({ 'aria-label': label, tabindex: '0' }),
      ]
    }
    return [
      modeExtensions,
      editorPlaceholder(placeholder),
      EditorView.contentAttributes.of({
        // CodeMirror's contenteditable is not a labelable native form control.
        'aria-labelledby': labelId,
        'aria-multiline': 'true',
        'aria-describedby': hasError ? `${errorId} ${keyboardHelpId}` : keyboardHelpId,
        ...(hasError ? { 'aria-invalid': 'true' } : {}),
      }),
    ]
  }, [modeExtensions, readOnly, label, placeholder, labelId, hasError, errorId, keyboardHelpId])

  useLayoutEffect(() => {
    onChangeRef.current = onChange
  }, [onChange])

  useLayoutEffect(() => {
    const editor = view.current
    // Controlled echoes leave the document, selection, and history untouched.
    if (!editor || value !== lastValue.current) {
      lastValue.current = value
      const state = EditorState.create({
        doc: value,
        extensions: [editorExtensions, configuration.of(fieldExtensions)],
      })
      if (editor) editor.setState(state)
      else {
        view.current = new EditorView({ state, parent: inlineHost.current! })
        view.current.setTabFocusMode(true)
      }
    } else if (configuration.get(editor.state) !== fieldExtensions) {
      editor.dispatch({ effects: configuration.reconfigure(fieldExtensions) })
    }
  }, [value, configuration, fieldExtensions])

  useLayoutEffect(
    () => () => {
      view.current?.destroy()
      view.current = null
    },
    []
  )

  const expandedHost = useCallback((host: HTMLDivElement | null) => {
    if (!host) return
    // The portal mounts separately; move the live view only once its host exists.
    const editor = view.current!
    movedState.current = editor.state
    host.append(editor.dom)
    editor.setTabFocusMode(false)
    editor.requestMeasure()
    return () => {
      if (view.current === editor && inlineHost.current) {
        movedState.current = editor.state
        inlineHost.current.append(editor.dom)
        editor.setTabFocusMode(true)
        editor.requestMeasure()
      }
    }
  }, [])

  function focusMovedEditor(event: Event) {
    event.preventDefault()
    const snapshot = movedState.current
    movedState.current = null
    const editor = view.current
    if (!editor) return

    editor.focus()
    if (!snapshot || snapshot.doc !== editor.state.doc) return
    editor.dispatch({
      selection: snapshot.selection,
      scrollIntoView: true,
      annotations: Transaction.addToHistory.of(false),
    })

    // CodeMirror can still have the pre-move native selection cached.
    const native = editor.contentDOM.ownerDocument.getSelection()
    if (!native) return
    const { anchorNode, anchorOffset, focusNode, focusOffset } = native
    const { anchor, head, from, empty, assoc } = snapshot.selection.main
    if (
      anchorNode &&
      focusNode &&
      editor.contentDOM.contains(anchorNode) &&
      editor.contentDOM.contains(focusNode) &&
      editor.posAtDOM(anchorNode, anchorOffset) === anchor &&
      editor.posAtDOM(focusNode, focusOffset) === head
    ) {
      return
    }

    const anchorDOM = editor.domAtPos(anchor, empty ? assoc || 1 : anchor === from ? 1 : -1)
    const headDOM = empty ? anchorDOM : editor.domAtPos(head, head === from ? 1 : -1)
    native.setBaseAndExtent(anchorDOM.node, anchorDOM.offset, headDOM.node, headDOM.offset)
  }

  const maximize = `Maximize ${label}`
  const restore = `Restore ${label}`
  const feedback = !readOnly && (
    <>
      <p
        id={errorId}
        role="status"
        className="mt-1 whitespace-pre-wrap text-xs text-destructive empty:sr-only"
      >
        {validationMessage}
      </p>
      <p id={keyboardHelpId} className="sr-only">
        {expanded ? 'Tab indents by default.' : 'Tab moves focus by default.'} Switch modes with
        Ctrl+M (Shift+Option+M on Mac).
      </p>
    </>
  )

  return (
    <Dialog.Root open={expanded} onOpenChange={setExpanded}>
      <div>
        {!readOnly && (
          <label
            id={labelId}
            className="mb-1 block text-xs font-medium text-muted-foreground"
            onClick={() => view.current?.focus()}
          >
            {label}
          </label>
        )}
        <div className={`${editorHostCls} flex items-start ${readOnly ? '' : 'h-32'}`}>
          {/* Keep Maximize reachable by Tab even when the editor uses Tab to indent. */}
          <Dialog.Trigger asChild>
            <button
              type="button"
              className={`${iconButtonCls} order-last m-1`}
              aria-label={maximize}
              title={maximize}
            >
              <Maximize2 className="h-4 w-4" aria-hidden="true" />
            </button>
          </Dialog.Trigger>
          <div
            ref={inlineHost}
            className={`min-w-0 flex-1 ${readOnly ? '[&_.cm-scroller]:max-h-64' : 'h-full'}`}
          />
        </div>
        {!expanded && feedback}
      </div>

      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-[60] bg-black/40 backdrop-blur-sm" />
        <Dialog.Content
          aria-describedby={undefined}
          className="fixed inset-0 z-[60] flex flex-col gap-2 bg-background p-5 focus:outline-none"
          onOpenAutoFocus={focusMovedEditor}
          onCloseAutoFocus={focusMovedEditor}
        >
          <div className="flex items-center justify-between gap-2">
            <Dialog.Title className="text-lg font-semibold text-foreground">{label}</Dialog.Title>
            <Dialog.Close asChild>
              <button type="button" className={iconButtonCls} aria-label={restore} title={restore}>
                <Minimize2 className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>
          <div ref={expandedHost} className={`${editorHostCls} min-h-0 flex-1`} />
          {feedback}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  )
}
