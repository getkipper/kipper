import { describe, expect, it } from 'vitest'
import { coerceCellValue } from '../cellValue'

describe('coerceCellValue', () => {
  it('turns numeric input into a number for numeric column types', () => {
    for (const type of ['integer', 'bigint', 'smallint', 'numeric', 'real', 'double precision',
      'int', 'tinyint(1)', 'bigint unsigned', 'mediumint', 'decimal(10,2)', 'double', 'float']) {
      expect(coerceCellValue({ type, nullable: false }, '42'), type).toBe(42)
    }
  })

  it('turns true and false into booleans for boolean columns', () => {
    expect(coerceCellValue({ type: 'boolean', nullable: false }, 'true')).toBe(true)
    expect(coerceCellValue({ type: 'boolean', nullable: false }, 'false')).toBe(false)
  })

  it('keeps enum and set labels as strings even when a label spells a type name', () => {
    expect(coerceCellValue({ type: "enum('print','001')", nullable: false }, '001')).toBe('001')
    expect(coerceCellValue({ type: "set('bool','true')", nullable: false }, 'true')).toBe('true')
  })

  it('keeps text, non-numeric input and interval values as strings', () => {
    expect(coerceCellValue({ type: 'varchar(255)', nullable: false }, '42')).toBe('42')
    expect(coerceCellValue({ type: 'integer', nullable: false }, 'abc')).toBe('abc')
    expect(coerceCellValue({ type: 'interval', nullable: false }, '1')).toBe('1')
  })

  it('keeps blank input on NOT NULL numeric columns and non-finite input as typed', () => {
    expect(coerceCellValue({ type: 'integer', nullable: false }, '')).toBe('')
    expect(coerceCellValue({ type: 'int', nullable: false }, '  ')).toBe('  ')
    expect(coerceCellValue({ type: 'double', nullable: true }, 'Infinity')).toBe('Infinity')
  })

  it('turns blank input on nullable numeric columns into null', () => {
    expect(coerceCellValue({ type: 'integer', nullable: true }, '')).toBeNull()
    expect(coerceCellValue({ type: 'decimal(10,2)', nullable: true }, '  ')).toBeNull()
  })

  it('keeps blank input on nullable text columns as an empty string', () => {
    expect(coerceCellValue({ type: 'varchar(255)', nullable: true }, '')).toBe('')
  })
})
