def main():
    K1, M, K2, P2, N2 = map(int, input().split())

    # Известный этаж в общей последовательности этажей
    F = (P2 - 1) * M + N2

    # Этаж не может существовать в таком доме
    if N2 > M:
        print("-1 -1")
        return

    possible_p = set()
    possible_n = set()

    def check(x):
        # Номер этажа квартиры K1 в общей последовательности
        floor = (K1 - 1) // x

        # Переводим общий номер этажа в подъезд и этаж
        p1 = floor // M + 1
        n1 = floor % M + 1

        possible_p.add(p1)
        possible_n.add(n1)

    if F == 1:
        # Перед первым этажом нет предыдущих этажей.
        # Поэтому x может быть любым числом >= K2.
        # Достаточно проверить значения до max(K1, K2).
        for x in range(K2, max(K1, K2) + 1):
            check(x)

    else:
        # i — позиция квартиры K2 внутри известного этажа
        for i in range(1, K2):
            numerator = K2 - i

            # Проверяем, получается ли целое количество квартир на этаже
            if numerator % (F - 1) != 0:
                continue

            x = numerator // (F - 1)

            # Квартира должна помещаться на этом этаже
            if i > x:
                continue

            check(x)

    # Ни одного подходящего варианта — противоречивые данные
    if not possible_p:
        print("-1 -1")
        return

    # Определяем, какие значения известны однозначно
    p1 = possible_p.pop() if len(possible_p) == 1 else 0
    n1 = possible_n.pop() if len(possible_n) == 1 else 0

    print(p1, n1)


if __name__ == '__main__':
    main()