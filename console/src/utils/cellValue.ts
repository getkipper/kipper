const NUMERIC_TYPE = /^((tiny|small|medium|big)?int(eger)?|numeric|decimal|real|double|float)\b/
const BOOLEAN_TYPE = /^bool(ean)?\b/

/**
 * Converts cell input for submission using the column's type and nullability.
 * Numeric columns convert input that parses as a finite number. Empty or
 * whitespace-only input becomes null for nullable numeric columns.
 * Boolean columns convert only the exact strings
 * 'true' and 'false'. All other input stays unchanged. Types are matched from the
 * start of the trimmed type name so enum and set labels such as enum('print') stay strings.
 */
export function coerceCellValue(column: { type: string; nullable: boolean }, buf: string): unknown {
  const lower = column.type.trim().toLowerCase()
  if (NUMERIC_TYPE.test(lower)) {
    if (buf.trim() === '') return column.nullable ? null : buf
    const n = Number(buf)
    if (Number.isFinite(n)) return n
  }
  if (BOOLEAN_TYPE.test(lower)) {
    if (buf === 'true') return true
    if (buf === 'false') return false
  }
  return buf
}
