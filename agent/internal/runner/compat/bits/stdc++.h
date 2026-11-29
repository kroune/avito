// A complete <bits/stdc++.h> for compilers that ship none or a partial one
// (Apple clang's SDK has a minimal shim without <random>, <bit>, <array>...).
// The judge compiles with GNU g++ on Linux where the real header includes
// the whole standard library, so a solution that builds there must build here.
#pragma once
#include <algorithm>
#include <any>
#include <array>
#include <atomic>
#include <bitset>
#include <cassert>
#include <cctype>
#include <cerrno>
#include <cfloat>
#include <charconv>
#include <chrono>
#include <climits>
#include <clocale>
#include <cmath>
#include <codecvt>
#include <complex>
#include <condition_variable>
#include <csetjmp>
#include <csignal>
#include <cstdarg>
#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <cwchar>
#include <cwctype>
#include <deque>
#include <exception>
#include <forward_list>
#include <fstream>
#include <functional>
#include <future>
#include <initializer_list>
#include <iomanip>
#include <ios>
#include <iosfwd>
#include <iostream>
#include <istream>
#include <iterator>
#include <limits>
#include <list>
#include <locale>
#include <map>
#include <memory>
#include <mutex>
#include <new>
#include <numeric>
#include <optional>
#include <ostream>
#include <queue>
#include <random>
#include <ratio>
#include <regex>
#include <scoped_allocator>
#include <set>
#include <shared_mutex>
#include <sstream>
#include <stack>
#include <stdexcept>
#include <streambuf>
#include <string>
#include <string_view>
#include <system_error>
#include <thread>
#include <tuple>
#include <type_traits>
#include <typeindex>
#include <typeinfo>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <valarray>
#include <variant>
#include <vector>
#if __cplusplus >= 202002L
#include <bit>
#include <compare>
#include <concepts>
#include <numbers>
#include <ranges>
#include <span>
#endif

// libstdc++ exposes a few internals that contest code uses unguarded and
// that GNU g++ accepts in C++17 mode. Provide them on other toolchains.
#if !defined(__GLIBCXX__)
namespace std {
template <typename T>
constexpr int __bit_width(T x) noexcept {
    int w = 0;
    unsigned long long v = static_cast<unsigned long long>(x);
    while (v) { ++w; v >>= 1; }
    return w;
}
template <typename T>
constexpr int __lg(T x) noexcept {
    return __bit_width(x) - 1;
}
}
#endif
