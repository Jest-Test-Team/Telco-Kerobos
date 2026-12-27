/** Validators built from the contract itself, so the stand-in cannot drift from it. */
import { readFileSync } from 'node:fs'
import Ajv2020 from 'ajv/dist/2020.js'
import addFormats from 'ajv-formats'
import { parse } from 'yaml'

export const spec = parse(readFileSync(new URL('../../../docs/api/openapi.yaml', import.meta.url), 'utf8'))

const ajv = new Ajv2020({ strict: false, allErrors: true })
addFormats(ajv)
ajv.addSchema(spec, 'contract')

const pointer = (path: string[]) => path.map((p) => encodeURIComponent(p.replaceAll('~', '~0').replaceAll('/', '~1'))).join('/')

export function errorsFor(path: string[], value: unknown): string | null {
  const validate = ajv.getSchema(`contract#/${pointer(path)}`)
  if (!validate) throw new Error(`no schema at ${path.join(' ')}`)
  return validate(value) ? null : ajv.errorsText(validate.errors)
}

/** The schema the contract gives for one answer, following `$ref` to a shared response. */
export function responseSchema(route: string, method: string, status: number): string[] {
  let path = ['paths', route, method, 'responses', String(status)]
  let node = spec.paths[route][method].responses[String(status)]
  if (!node) throw new Error(`the contract has no ${status} for ${method} ${route}`)
  if (node.$ref) {
    path = node.$ref.slice(2).split('/')
    node = path.reduce((at: any, key: string) => at[key], spec)
  }
  const type = Object.keys(node.content)[0]!
  return [...path, 'content', type, 'schema']
}
