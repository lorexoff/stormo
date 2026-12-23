import unittest

from add import total


class AddTest(unittest.TestCase):
    def test_adds_two_numbers(self):
        self.assertEqual(total(2, 3), 5)


if __name__ == "__main__":
    unittest.main()
