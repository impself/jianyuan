namespace example {
class Worker {
public:
    [[deprecated("use work")]] int old() { return 0; }
    int work(int value) { return value; }
    int work() { return 1; }
    int outside() const;
};

int Worker::outside() const { return 2; }

struct Frame { int size; };
int main() { return 0; }
}

__declspec(dllexport) int exported() { return 1; }

template <typename T>
T keep(T value) { return value; }
