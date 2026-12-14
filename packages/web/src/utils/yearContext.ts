/**
 * Year Context - Encapsulates year-related state and derived flags
 *
 * Provides a single source of truth for whether we're viewing current/past/future years
 * and whether time-based calculations (pacing, days remaining, etc.) make sense.
 */

export interface YearContext {
  /** The year being viewed */
  year: number;

  /** Whether this is the current calendar year */
  isCurrentYear: boolean;

  /** Whether this year is in the past */
  isPastYear: boolean;

  /** Whether this year is in the future */
  isFutureYear: boolean;

  /**
   * Days elapsed in the year (from Jan 1 to today)
   * - Current year: Actual days elapsed
   * - Past year: Full year (365 or 366)
   * - Future year: 0
   */
  daysElapsed: number;

  /**
   * Days remaining in the year (from today to Dec 31)
   * - Current year: Actual days remaining (can be 0 on Dec 31)
   * - Past year: 0 (year is complete)
   * - Future year: Full year (365 or 366)
   */
  daysRemaining: number;

  /**
   * Whether pacing calculations make sense
   * True only for current year with days remaining
   */
  shouldShowPacing: boolean;

  /**
   * Whether to show "days elapsed" metrics
   * True for current and past years
   */
  shouldShowProgress: boolean;
}

import { getTodayUtcAnchored } from "./dateUtils";

/**
 * Create a YearContext for the given year
 * Calculates all year-related flags and time metrics
 */
export function createYearContext(year: number): YearContext {
  // getTodayUtcAnchored() returns today's calendar date at UTC midnight
  // (see dateUtils.ts). Use .getTime()/UTC getters for day arithmetic since
  // the value is already a clean UTC-midnight timestamp.
  const today = getTodayUtcAnchored();
  const currentYear = today.getUTCFullYear();

  const isCurrentYear = year === currentYear;
  const isPastYear = year < currentYear;
  const isFutureYear = year > currentYear;

  // Calculate days in the year (handle leap years)
  const daysInYear = isLeapYear(year) ? 366 : 365;

  let daysElapsed: number;
  let daysRemaining: number;

  if (isCurrentYear) {
    // Current year: calculate actual elapsed/remaining
    const todayMs = today.getTime();
    const startOfYearMs = Date.UTC(year, 0, 1);
    const endOfYearMs = Date.UTC(year, 11, 31);

    // Days elapsed = days from Jan 1 to today (inclusive of both endpoints)
    daysElapsed = Math.floor((todayMs - startOfYearMs) / (1000 * 60 * 60 * 24)) + 1;

    // Days remaining = days from today to Dec 31 (inclusive of both endpoints)
    daysRemaining = Math.max(0, Math.floor((endOfYearMs - todayMs) / (1000 * 60 * 60 * 24)) + 1);
  } else if (isPastYear) {
    // Past year: year is complete
    daysElapsed = daysInYear;
    daysRemaining = 0;
  } else {
    // Future year: hasn't started yet
    daysElapsed = 0;
    daysRemaining = daysInYear;
  }

  // Derived flags
  const shouldShowPacing = isCurrentYear && daysRemaining > 0;
  const shouldShowProgress = isCurrentYear || isPastYear;

  return {
    year,
    isCurrentYear,
    isPastYear,
    isFutureYear,
    daysElapsed,
    daysRemaining,
    shouldShowPacing,
    shouldShowProgress,
  };
}

/**
 * Check if a year is a leap year
 */
function isLeapYear(year: number): boolean {
  return (year % 4 === 0 && year % 100 !== 0) || year % 400 === 0;
}

/**
 * Days in a calendar year: 366 in leap years, otherwise 365. `daysElapsed` and
 * `daysRemaining` both count today, so their sum is one more than this.
 */
export function getDaysInYear(year: number): number {
  return isLeapYear(year) ? 366 : 365;
}

/**
 * How much of the year has elapsed, from 0 to 1, with today counted as elapsed: pacing
 * asks where you should stand by the end of today.
 *
 * Every pacing calculation shares this, so a goal's status, its pace tick and the hero's
 * "goals on pace" always agree. Dividing by `daysElapsed + daysRemaining` instead counts
 * today twice, which understates the share by a day.
 */
export function getYearElapsedShare(
  yearContext: Pick<YearContext, "year" | "daysElapsed">
): number {
  const daysInYear = getDaysInYear(yearContext.year);
  return daysInYear > 0 ? Math.min(1, yearContext.daysElapsed / daysInYear) : 0;
}

/**
 * Whether it's too early to say if a goal is on pace: nothing logged, and the year's first
 * day isn't over. That day counts as elapsed (see `getYearElapsedShare`), so judged by the
 * share alone every goal would read as behind from midnight on 1 January.
 *
 * Every goal status shares this, so the dashboard and the sport page agree.
 */
export function isTooEarlyToPace(
  currentValue: number,
  yearContext: Pick<YearContext, "daysElapsed">
): boolean {
  return currentValue <= 0 && yearContext.daysElapsed <= 1;
}
