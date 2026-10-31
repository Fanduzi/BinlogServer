#!/usr/bin/env python3
# input: GTID interval and event-order representations
# output: checks equivalence to ordinary sets and bounded representation at soak scale
# pos: offline correctness and scale regressions for the H1 verdict
# note: if this file changes, update this header and scripts/soak/README.md.
import random
import unittest

from gtid_intervals import GtidEvents, Intervals


class IntervalsTest(unittest.TestCase):
    def test_set_operations_match_python_sets(self):
        rng = random.Random(17)
        for _ in range(200):
            a = {rng.randint(1, 200) for _ in range(rng.randint(0, 100))}
            b = {rng.randint(1, 200) for _ in range(rng.randint(0, 100))}
            left, right = Intervals(), Intervals()
            for item in rng.sample(sorted(a), len(a)):
                left.add(item)
            for item in rng.sample(sorted(b), len(b)):
                right.add(item)
            self.assertEqual(set(left), a)
            self.assertEqual(set(left | right), a | b)
            self.assertEqual(set(left - right), a - b)
            self.assertEqual(len(left), len(a))
            for item in range(1, 201):
                self.assertEqual(item in left, item in a)
            limit = rng.randint(1, 200)
            self.assertEqual(set(left.through(limit)), {item for item in a if item <= limit})
            self.assertEqual(left.first(3), sorted(a)[:3])

    def test_contiguous_production_range_stays_compact(self):
        original = Intervals()
        original.update(range(1, 43_200_001))
        removed = Intervals()
        removed.add_range(2_000_000, 3_000_000)
        remaining = original - removed
        self.assertEqual(len(original.ranges), 1)
        self.assertEqual(len(remaining.ranges), 2)
        self.assertEqual(len(remaining), 43_200_000 - 1_000_001)
        self.assertEqual(remaining.maximum(), 43_200_000)
        self.assertEqual(remaining.first(3), [1, 2, 3])

    def test_event_runs_preserve_order_and_duplicates(self):
        items = [("a", 1), ("a", 2), ("b", 1), ("a", 2), ("a", 3), ("a", 1)]
        events = GtidEvents()
        for uuid, number in items:
            events.append(uuid, number)
        self.assertEqual(list(events), items)
        self.assertEqual(len(events.runs), 4)

    def test_many_consecutive_events_use_one_run(self):
        events = GtidEvents()
        for number in range(1, 100_001):
            events.append("a", number)
        self.assertEqual(events.runs, [("a", 1, 100_000)])


if __name__ == "__main__":
    unittest.main()
