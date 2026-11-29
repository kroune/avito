#include "io.hpp"

void spec(IO& io) {
    auto value = io.integer(1, 3, "value");
    io.eoln();
    io.ensure(value == 4, "impossible constraint");
    io.eof();
}
