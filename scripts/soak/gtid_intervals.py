#!/usr/bin/env python3
# input: GTID sequence numbers, ranges and ordered events
# output: compact interval set operations and lossless ordered event runs
# pos: bounded representation for the soak verdict's GTID comparisons
# note: if this file changes, update this header and scripts/soak/README.md.
from bisect import bisect_left, bisect_right
from itertools import islice


class Intervals:
    def __init__(self):
        self.ranges = []

    def add(self, value):
        self.add_range(value, value)

    def add_range(self, start, end):
        if start > end:
            return
        i = bisect_left(self.ranges, (start,))
        if i and self.ranges[i - 1][1] + 1 >= start:
            i -= 1
        j = i
        while j < len(self.ranges) and self.ranges[j][0] <= end + 1:
            start = min(start, self.ranges[j][0])
            end = max(end, self.ranges[j][1])
            j += 1
        self.ranges[i:j] = [(start, end)]

    def update(self, values):
        if isinstance(values, Intervals):
            for start, end in values.ranges:
                self.add_range(start, end)
        elif isinstance(values, range) and values.step == 1:
            self.add_range(values.start, values.stop - 1)
        else:
            for value in values:
                self.add(value)

    def __contains__(self, value):
        i = bisect_right(self.ranges, (value, float("inf"))) - 1
        return i >= 0 and self.ranges[i][1] >= value

    def covers_range(self, start, end):
        i = bisect_right(self.ranges, (start, float("inf"))) - 1
        return i >= 0 and self.ranges[i][1] >= end

    def __iter__(self):
        for start, end in self.ranges:
            yield from range(start, end + 1)

    def __len__(self):
        return sum(end - start + 1 for start, end in self.ranges)

    def __or__(self, other):
        result = Intervals()
        result.update(self)
        result.update(other)
        return result

    def __ior__(self, other):
        self.update(other)
        return self

    def __sub__(self, other):
        if not isinstance(other, Intervals):
            other_intervals = Intervals()
            other_intervals.update(other)
            other = other_intervals
        result = Intervals()
        j = 0
        for start, end in self.ranges:
            while j < len(other.ranges) and other.ranges[j][1] < start:
                j += 1
            pos, k = start, j
            while k < len(other.ranges) and other.ranges[k][0] <= end:
                lo, hi = other.ranges[k]
                if pos < lo:
                    result.ranges.append((pos, min(end, lo - 1)))
                pos = max(pos, hi + 1)
                if pos > end:
                    break
                k += 1
            if pos <= end:
                result.ranges.append((pos, end))
        return result

    def through(self, limit):
        result = Intervals()
        for start, end in self.ranges:
            if start > limit:
                break
            result.ranges.append((start, min(end, limit)))
        return result

    def maximum(self):
        if not self.ranges:
            raise ValueError("empty GTID set")
        return self.ranges[-1][1]

    def first(self, count):
        return list(islice(self, count))


class GtidEvents:
    def __init__(self):
        self.runs = []

    def append(self, uuid, number):
        if self.runs and self.runs[-1][0] == uuid and self.runs[-1][2] + 1 == number:
            old_uuid, start, _ = self.runs[-1]
            self.runs[-1] = (old_uuid, start, number)
        else:
            self.runs.append((uuid, number, number))

    def __iter__(self):
        for uuid, start, end in self.runs:
            for number in range(start, end + 1):
                yield uuid, number
