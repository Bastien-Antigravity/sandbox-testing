import sys

def test_func():
    assert isinstance(sys.argv, list) and len(sys.argv) >= 1
    print("Integration test job executed successfully!")
    print(f"Args: {sys.argv}")

if __name__ == "__main__":
    test_func()
